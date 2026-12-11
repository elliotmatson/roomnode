package web

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// statusView is a section's status in plain words: a coloured dot, a short
// state, a few detail rows, and the raw JSON for the curious.
type statusView struct {
	Dot   string    `json:"dot"` // ok, warn, bad or "" (grey)
	Text  string    `json:"text"`
	Rows  []InfoRow `json:"rows,omitempty"`
	Error string    `json:"error,omitempty"`
	// ActionLabel/ActionURL: a link to finish setup (e.g. Tailscale login).
	ActionLabel string `json:"action_label,omitempty"`
	ActionURL   string `json:"action_url,omitempty"`
	Raw         string `json:"-"`
}

// portLink is an action link to a port on this device: ":9999/".
var portLink = regexp.MustCompile(`^:[0-9]{1,5}/$`)

// onThisDevice completes a port-only action link with the host name the
// browser used for the dashboard, or drops it when there is no request
// (the overview's summary has no link).
func (v *statusView) onThisDevice(r *http.Request) {
	if v == nil || !portLink.MatchString(v.ActionURL) {
		return
	}
	host := ""
	if r != nil {
		host = r.Host
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			host = h
		}
	}
	if host == "" || strings.ContainsAny(host, "/@?#") {
		v.ActionLabel, v.ActionURL = "", ""
		return
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	v.ActionURL = "http://" + host + v.ActionURL
}

// friendlyStatus understands the status shapes roomnode's sections report
// (add-on units, the orchestrator client, the NDI runtime) and falls back
// to listing simple values.
func friendlyStatus(st any) *statusView {
	if st == nil {
		return nil
	}
	m := toMap(st)
	raw, _ := json.MarshalIndent(st, "", "  ")
	v := &statusView{Raw: string(raw)}
	if a, ok := st.(interface{ StatusAction() (string, string) }); ok {
		// https:// links go out as they are; a port-only link (":9999/") is
		// a page on this device, completed by onThisDevice.
		if label, u := a.StatusAction(); strings.HasPrefix(u, "https://") || portLink.MatchString(u) {
			v.ActionLabel, v.ActionURL = label, u
		}
	}
	v.Error = str(m["error"])
	switch unit, _ := m["state"].(map[string]any); {
	case unit != nil:
		addonStatus(v, m, unit)
	case m["enrolled"] != nil:
		fleetStatus(v, m)
	case m["license_url"] != nil:
		ndiStatus(v, m)
	case m["to_download"] != nil:
		presentationStatus(v, m)
	default:
		v.Rows = flatten(m, "error")
	}
	if v.Error != "" && v.Dot == "" {
		v.Dot = "bad"
	}
	return v
}

func addonStatus(v *statusView, m, unit map[string]any) {
	enabled, _ := m["enabled"].(bool)
	active := str(unit["active_state"])
	switch {
	case str(unit["load_state"]) == "not-found" && !enabled:
		v.Text = "Off"
	case active == "active" || active == "reloading":
		v.Dot, v.Text = "ok", "Running"
	case active == "activating":
		v.Dot, v.Text = "warn", "Starting"
	case active == "failed":
		v.Dot, v.Text = "bad", "Stopped with an error"
	case enabled:
		v.Dot, v.Text = "warn", "Not running"
	default:
		v.Text = "Off"
	}
	if d, ok := m["download"].(map[string]any); ok {
		downloadStatus(v, d)
	}
	if s := str(m["blocked"]); s != "" && !enabled {
		v.Rows = append(v.Rows, InfoRow{"Can't turn on", s})
	}
	if s := str(m["version"]); s != "" {
		v.Rows = append(v.Rows, InfoRow{"Version", s})
	}
	if x, ok := m["extra"].(map[string]any); ok {
		if s := str(x["backend_state"]); s != "" { // Tailscale
			v.Rows = append(v.Rows, InfoRow{"Tailscale", tailscaleState(s)})
			if s == "NeedsLogin" && enabled {
				v.Dot, v.Text = "warn", "Needs login"
			}
		}
		if s := str(x["dns_name"]); s != "" {
			v.Rows = append(v.Rows, InfoRow{"Name", strings.TrimSuffix(s, ".")})
		}
		if ips := list(x["ips"]); len(ips) > 0 {
			v.Rows = append(v.Rows, InfoRow{"Addresses", strings.Join(ips, ", ")})
		}
		if shared, ok := x["shared"].([]any); ok {
			for _, a := range shared {
				if m, ok := a.(map[string]any); ok {
					val := str(m["url"])
					if pub, _ := m["public"].(bool); pub {
						val += " (public)"
					}
					v.Rows = append(v.Rows, InfoRow{str(m["name"]), val})
				}
			}
		}
		if s := str(x["share_error"]); s != "" && v.Error == "" {
			v.Error = s
		}
		v.Rows = append(v.Rows, flatten(x, "backend_state", "dns_name", "ips", "login_url", "shared", "share_error")...)
	}
	if b, _ := m["adopted"].(bool); b {
		v.Rows = append(v.Rows, InfoRow{"Note", "This service was already set up on the device; roomnode leaves it as it was until you save here."})
	}
	// The systemd unit name is in Technical details (Raw).
}

// downloadStatus shows the install of a downloaded add-on (Companion,
// Satellite): progress while it downloads, the error if it failed.
func downloadStatus(v *statusView, d map[string]any) {
	title, ver := str(d["title"]), str(d["version"])
	name := strings.TrimSpace(title + " " + ver)
	switch str(d["state"]) {
	case "downloading":
		text := "Downloading " + name
		if done, total := num(d["done"]), num(d["total"]); total > 0 {
			text += fmt.Sprintf(": %d%%", int(done*100/total))
		}
		v.Dot, v.Text = "warn", text+"…"
	case "unpacking":
		v.Dot, v.Text = "warn", "Installing "+name+"…"
	case "error":
		v.Dot, v.Text = "bad", "Couldn't download "+name
		if e := str(d["error"]); e != "" && v.Error == "" {
			v.Error = e
		}
	}
}

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case json.Number:
		f, _ := x.Float64()
		return f
	}
	return 0
}

func tailscaleState(s string) string {
	switch s {
	case "Running":
		return "Connected"
	case "NeedsLogin":
		return "Needs login"
	case "Stopped":
		return "Stopped"
	case "Starting":
		return "Connecting"
	}
	return s
}

func fleetStatus(v *statusView, m map[string]any) {
	enabled, _ := m["enabled"].(bool)
	enrolled, _ := m["enrolled"].(bool)
	lastErr := str(m["last_error"])
	switch {
	case !enabled:
		v.Text = "Not managed"
	case enrolled && lastErr == "":
		v.Dot, v.Text = "ok", "Connected"
	case enrolled:
		v.Dot, v.Text = "warn", "Enrolled, but can't reach the orchestrator"
	case lastErr != "":
		v.Dot, v.Text = "bad", "Not enrolled yet"
	default:
		v.Dot, v.Text = "warn", "Enrolling…"
	}
	v.Error = lastErr
	if s := str(m["device_id"]); s != "" {
		v.Rows = append(v.Rows, InfoRow{"Device ID", s})
	}
	if s := str(m["last_contact"]); s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			s = HumanDuration(time.Since(t)) + " ago"
		}
		v.Rows = append(v.Rows, InfoRow{"Last contact", s})
	}
	if s := str(m["config_version"]); s != "" && s != "0" {
		v.Rows = append(v.Rows, InfoRow{"Settings version", s})
	}
}

func ndiStatus(v *statusView, m map[string]any) {
	switch str(m["state"]) {
	case "installed":
		v.Dot, v.Text = "ok", "Installed"
	case "downloading":
		v.Dot, v.Text = "warn", "Downloading…"
	case "error":
		v.Dot, v.Text = "bad", "Problem"
	case "license-not-accepted":
		v.Text = "Not installed"
	default:
		v.Text = "Not installed"
	}
	if s := str(m["version"]); s != "" {
		v.Rows = append(v.Rows, InfoRow{"Version", s})
	}
}

// presentationStatus shows what the orchestrator's presentation plays now
// and next.
func presentationStatus(v *statusView, m map[string]any) {
	num := func(k string) int { n, _ := strconv.Atoi(str(m[k])); return n }
	switch playing := str(m["playing"]); {
	case playing != "" && m["paused"] == true:
		v.Dot, v.Text = "warn", playing+", paused"
	case playing != "":
		v.Dot, v.Text = "ok", playing
	default:
		v.Text = "Nothing playing"
	}
	if o := str(m["override"]); o != "" {
		// What someone picked instead of the schedule, by whom, until when.
		val := o
		if by := str(m["by"]); by != "" {
			val += ", from " + by
		}
		if t, err := time.Parse(time.RFC3339, str(m["until"])); err == nil {
			val += ", until " + t.Format("15:04")
		}
		v.Rows = append(v.Rows, InfoRow{"Instead of schedule", val})
	}
	if next := str(m["next"]); next != "" {
		when := str(m["next_at"])
		if t, err := time.Parse(time.RFC3339, when); err == nil {
			when = t.Format("Mon 2 Jan 15:04")
		}
		v.Rows = append(v.Rows, InfoRow{"Next", next + ", " + when})
	}
	if str(m["playing"]) != "" {
		v.Rows = append(v.Rows, InfoRow{"Slides", fmt.Sprint(num("slides"))})
	}
	if total := num("to_download"); total > 0 {
		v.Rows = append(v.Rows, InfoRow{"Downloaded", fmt.Sprintf("%d of %d files", num("downloaded"), total)})
		if num("downloaded") < total && v.Dot == "ok" {
			v.Dot = "warn"
		}
	}
	probs, _ := m["problems"].([]any)
	for _, pr := range probs {
		v.Rows = append(v.Rows, InfoRow{"Problem", str(pr)})
	}
	if len(probs) > 0 && v.Dot != "bad" {
		v.Dot = "warn"
	}
}

// flatten lists a map's simple values as rows, keys humanized.
func flatten(m map[string]any, skip ...string) []InfoRow {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []InfoRow
outer:
	for _, k := range keys {
		for _, s := range skip {
			if k == s {
				continue outer
			}
		}
		var val string
		switch x := m[k].(type) {
		case string, json.Number, float64:
			val = str(x)
		case bool:
			val = map[bool]string{true: "Yes", false: "No"}[x]
		case []any:
			val = strings.Join(list(x), ", ")
		default:
			continue
		}
		if val != "" {
			out = append(out, InfoRow{humanize(k), val})
		}
	}
	return out
}

func humanize(k string) string {
	k = strings.ReplaceAll(k, "_", " ")
	if k == "" {
		return k
	}
	return strings.ToUpper(k[:1]) + k[1:]
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

func list(v any) []string {
	xs, _ := v.([]any)
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		if s := str(x); s != "" {
			out = append(out, s)
		}
	}
	return out
}
