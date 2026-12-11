package server

// Plain-language pieces of a room's page: friendly add-on states, source
// kinds, settings grouped like the room's own sidebar, and command
// results. The wording matches the device dashboard (internal/web).

import (
	"encoding/json"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// sourceKind is how the device dashboard names a kind of source.
func sourceKind(kind string) string {
	switch kind {
	case "ndi":
		return "NDI video"
	case "airplay":
		return "Phones and Macs"
	case "web":
		return "Web page"
	case "slides": // rooms before Presentations took over Slides
		return "Pictures"
	case "idle":
		return "Clock and message"
	case "presentation":
		return "Slideshow"
	case "hdmi":
		return "HDMI input"
	}
	return kind
}

// addonTitles name add-ons a room reports without a settings section.
var addonTitles = map[string]string{
	"tailscale": "Tailscale", "satellite": "Companion Satellite", "companion": "Companion",
	"beszel": "Beszel agent", "beszelhub": "Beszel hub", "uptimekuma": "Uptime Kuma", "nut": "UPS sharing",
	"ser2net": "Serial ports over the network", "usbip": "USB over the network", "ndi": "NDI", "aes67": "AES67",
}

type addonRow struct {
	Name, Title string
	State       string // Running, Off, Stopped with an error, or the raw state
	Dot         string
	Detail      string // the raw state, under "Technical details"
}

func addonRows(states map[string]string, titles map[string]string) []addonRow {
	out := make([]addonRow, 0, len(states))
	for name, st := range states {
		r := addonRow{Name: name, Title: titles[name], Dot: addonDot(st)}
		if r.Title == "" {
			r.Title = addonTitles[name]
		}
		if r.Title == "" {
			r.Title = name
		}
		switch r.Dot {
		case "ok":
			r.State = "Running"
		case "bad":
			r.State, r.Detail = "Stopped with an error", st
		case "":
			r.State = "Off"
		default:
			r.State = strings.ToUpper(st[:1]) + st[1:]
		}
		out = append(out, r)
	}
	// Problems first, then running, then off; by title within each.
	rank := map[string]int{"bad": 0, "warn": 1, "ok": 2, "": 3}
	sort.Slice(out, func(i, j int) bool {
		if rank[out[i].Dot] != rank[out[j].Dot] {
			return rank[out[i].Dot] < rank[out[j].Dot]
		}
		return out[i].Title < out[j].Title
	})
	return out
}

// settingsGroup is one heading of a room's settings links, as in the
// room's own sidebar: Display, Services, System.
type settingsGroup struct {
	Name  string
	Links []sectionLink
}

func sectionNav(sec fleetapi.SectionSchema) string {
	switch sec.Group {
	case "Display", "Services", "System":
		return sec.Group
	}
	switch sec.Name {
	case "display", "ndi":
		return "Display"
	case "auth", "fleet":
		return "System"
	}
	return "Services"
}

func settingsGroups(secs []fleetapi.SectionSchema) []settingsGroup {
	by := map[string][]sectionLink{}
	for _, sec := range secs {
		n := sectionNav(sec)
		by[n] = append(by[n], sectionLink{Name: sec.Name, Title: sec.Title, Group: n, HasForm: len(sec.Fields) > 0})
	}
	var out []settingsGroup
	for _, n := range []string{"Display", "Services", "System"} {
		if l := by[n]; len(l) > 0 {
			sort.Slice(l, func(i, j int) bool { return l[i].Title < l[j].Title })
			out = append(out, settingsGroup{Name: n, Links: l})
		}
	}
	return out
}

// commandRow is one line of a room's recent activity.
type commandRow struct {
	commandInfo
	What, Result, Dot string
	By                string // who asked, in words ("Sam's link")
}

func commandRows(cmds []commandInfo, titles map[string]string) []commandRow {
	out := make([]commandRow, 0, len(cmds))
	for _, c := range cmds {
		r := commandRow{commandInfo: c, What: cmdLabel(c), By: byText(c.CreatedBy)}
		if c.Type == fleetapi.CmdSetSection {
			var a fleetapi.SetSectionArgs
			json.Unmarshal(c.Args, &a)
			if t := titles[a.Section]; t != "" {
				r.What = "Change settings: " + t
			}
		}
		switch c.State {
		case "done":
			r.Result, r.Dot = "Done", "ok"
		case "failed":
			r.Result, r.Dot = "Didn't work", "bad"
		case "expired":
			r.Result, r.Dot = "Didn't reach the room", "bad"
		default:
			r.Result, r.Dot = "Waiting for the room", "info"
		}
		out = append(out, r)
	}
	return out
}

// dashLink is one address of the room's own dashboard.
type dashLink struct{ URL, Text string }

var tailnet = netip.MustParsePrefix("100.64.0.0/10")

// dashboardLinks are the room's IPv4 addresses as links to its dashboard
// (port 80), local network first.
func dashboardLinks(ips []string) []dashLink {
	var local, ts []dashLink
	for _, s := range ips {
		a, err := netip.ParseAddr(strings.TrimSpace(s))
		if err != nil || !a.Is4() || a.IsLoopback() || a.IsLinkLocalUnicast() {
			continue
		}
		l := dashLink{URL: "http://" + a.String() + "/", Text: a.String()}
		if tailnet.Contains(a) {
			l.Text += " (Tailscale)"
			ts = append(ts, l)
		} else {
			local = append(local, l)
		}
	}
	return append(local, ts...)
}

// pictureAge says how old a screen preview is.
func pictureAge(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	a := ago(at)
	if a == "just now" {
		return "Picture from just now"
	}
	return "Picture from " + a
}
