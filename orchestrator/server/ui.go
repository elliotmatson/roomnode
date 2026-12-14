package server

// The admin UI: server-rendered html/template pages (templates/) styled
// with the shared roomnode stylesheet (internal/ui, served at /ui-static/)
// plus a small orchestrator stylesheet and script (static/). Layout follows
// the device dashboard: sidebar, header, cards. The device page talks to the
// device through the command channel and refreshes itself every few seconds.

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
	"github.com/elliotmatson/roomnode/internal/ui"

	roompres "github.com/elliotmatson/roomnode/internal/presentation"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

var funcs = template.FuncMap{
	"ago":  ago,
	"join": strings.Join,
	"keys": sortedKeys,
	"when": func(t time.Time) string {
		if t.Unix() <= 0 {
			return "never"
		}
		return t.Local().Format("Jan 2, 15:04")
	},
	"whenp": func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.Local().Format("Jan 2, 15:04")
	},
	"bytes": func(n int64) string {
		switch {
		case n >= 1<<30:
			return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
		case n >= 1<<20:
			return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
		case n >= 1<<10:
			return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
		}
		return fmt.Sprintf("%d B", n)
	},
	"addonDot": addonDot,
	"cmdLabel": cmdLabel,
	"cmdDot": func(state string) string {
		switch state {
		case "done":
			return "ok"
		case "failed", "expired":
			return "bad"
		}
		return "info"
	},
	"pct": func(f float64) string { return strconv.FormatFloat(f*100, 'f', -1, 64) + "%" },
	"stage": func(r rolloutView) string {
		if r.Stage < len(r.Stages) {
			return fmt.Sprintf("%d%%", r.Stages[r.Stage])
		}
		return ""
	},
	"trunc": func(s string, n int) string {
		if r := []rune(s); len(r) > n {
			return string(r[:n-1]) + "…"
		}
		return s
	},
	"asset":      assetURL,
	"kind":       sourceKind,
	"inc":        func(n int) int { return n + 1 },
	"hasPrefix":  strings.HasPrefix,
	"add":        func(a, b int) int { return a + b },
	"tagDeleteQ": tagDeleteQuestion,
	// navItem says whether a sidebar link is the current page.
	"navItem": func(cur, want string) struct{ On bool } { return struct{ On bool }{cur == want} },
	"pathesc": url.PathEscape,
}

// assetURL adds a content hash to a stylesheet or script URL so browsers
// pick up a new version right after an upgrade despite the short cache.
func assetURL(p string) string {
	var fsys fs.FS
	var name string
	switch {
	case strings.HasPrefix(p, "/ui-static/"):
		fsys, name = ui.Static, strings.TrimPrefix(p, "/ui-static/")
	case strings.HasPrefix(p, "/ui/static/"):
		fsys, name = staticFS, "static/"+strings.TrimPrefix(p, "/ui/static/")
	default:
		return p
	}
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		return p
	}
	sum := sha256.Sum256(b)
	return p + "?v=" + hex.EncodeToString(sum[:4])
}

func ago(t time.Time) string {
	if t.Unix() <= 0 {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < 10*time.Second:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%d seconds ago", int(d.Seconds()))
	case d < 2*time.Minute:
		return "a minute ago"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes ago", int(d.Minutes()))
	case d < 2*time.Hour:
		return "an hour ago"
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}

func addonDot(state string) string {
	switch {
	case state == "running" || state == "active":
		return "ok"
	case strings.HasPrefix(state, "error"), state == "failed":
		return "bad"
	case state == "stopped" || state == "inactive" || state == "disabled" || state == "":
		return ""
	}
	return "warn"
}

func cmdLabel(c commandInfo) string {
	switch c.Type {
	case fleetapi.CmdSelectSource:
		var a fleetapi.SelectSourceArgs
		json.Unmarshal(c.Args, &a)
		return "Show " + a.Source
	case fleetapi.CmdIdentify:
		return "Identify (show the name on screen)"
	case fleetapi.CmdRestart:
		return "Restart the screen"
	case fleetapi.CmdReboot:
		return "Restart the device"
	case fleetapi.CmdSetSection:
		var a fleetapi.SetSectionArgs
		json.Unmarshal(c.Args, &a)
		return "Change settings: " + a.Section
	case fleetapi.CmdPreview:
		return "Refresh preview"
	case fleetapi.CmdPresentation:
		var a fleetapi.PresentationArgs
		json.Unmarshal(c.Args, &a)
		return presActionLabel(a)
	}
	return c.Type
}

// parsePages builds one template set per page: layout, the shared form
// templates (internal/ui: rn-fields, rn-field, ...) and the page.
func parsePages() (map[string]*template.Template, error) {
	names, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	out := map[string]*template.Template{}
	for _, n := range names {
		base := strings.TrimSuffix(filepath.Base(n), ".html")
		if base == "layout" {
			continue
		}
		t := template.New(base).Funcs(funcs)
		if _, err := ui.Templates(t); err != nil {
			return nil, fmt.Errorf("form templates: %w", err)
		}
		t, err := t.ParseFS(templateFS, "templates/layout.html", n)
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", n, err)
		}
		out[base] = t
	}
	return out, nil
}

// pageData is what every page template gets.
type pageData struct {
	Title  string
	Nav    string // active sidebar entry
	User   string
	CSRF   string
	Notice string
	Error  string
	Rooms  []roomLink
	Live   int    // seconds between live refreshes; 0 = off
	Plain  bool   // no sidebar (login)
	Body   string // template to render inside the layout
	D      any    // page data
}

type roomLink struct {
	ID, Name, Dot string
	Active        bool
}

func (s *Server) render(w http.ResponseWriter, status int, name string, p *pageData) {
	t, ok := s.pages[name]
	if !ok {
		s.log.Error("render: no such page", "page", name)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var buf strings.Builder
	if err := t.ExecuteTemplate(&buf, "layout", p); err != nil {
		s.log.Error("render", "page", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'; form-action 'self' https:")
	w.WriteHeader(status)
	io.WriteString(w, buf.String())
}

// page starts a pageData for a signed-in admin, with any flash message
// passed in the query (?notice= / ?error=).
func (s *Server) page(r *http.Request, ss session, title, nav string) *pageData {
	p := &pageData{Title: title, Nav: nav, User: ss.User, CSRF: ss.CSRF(),
		Notice: r.URL.Query().Get("notice"), Error: r.URL.Query().Get("error")}
	p.Rooms, _ = s.roomLinks(r.Context())
	return p
}

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, status int, msg string) {
	d := map[string]any{
		"Password": s.passwordEnabled(),
		"Next":     safeNext(r.FormValue("next")),
		"SSO":      s.oidc != nil,
	}
	if s.oidc != nil {
		d["SSOName"] = s.oidc.cfg.ProviderName
	}
	s.render(w, status, "login", &pageData{Title: "Sign in", Plain: true, Error: msg, D: d})
}

// uiFail shows an error: JSON for script requests, a page otherwise.
func (s *Server) uiFail(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if wantsJSON(r) {
		writeJSON(w, status, map[string]any{"ok": false, "error": msg})
		return
	}
	p := &pageData{Title: "Something went wrong", Error: msg, Plain: status == http.StatusUnauthorized}
	if ss, ok := s.sessionFrom(r); ok {
		p = s.page(r, ss, "Something went wrong", "")
		p.Error = msg
	}
	s.render(w, status, "error", p)
}

func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

// back redirects to a page with a flash message.
func back(w http.ResponseWriter, r *http.Request, to, notice, errMsg string) {
	q := url.Values{}
	if notice != "" {
		q.Set("notice", notice)
	}
	if errMsg != "" {
		q.Set("error", errMsg)
	}
	if len(q) > 0 {
		to += "?" + q.Encode()
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// ---- device views ----

// deviceView adds what the pages show about a device.
type deviceView struct {
	fleetapi.Device
	Name      string
	Dot       string // ok, warn, bad
	StateText string
	Sync      string // "Up to date", "Updating…", "Settings problem"
	SyncDot   string
	Can       map[string]bool
	// Set on the room's page only (from status fields newer rooms send).
	NoScreen bool   // the room reports no screen connected
	Problem  string // why its settings didn't apply, in full
	// PresProblems counts what stops its presentations playing as they
	// should.
	PresProblems int
	// Sound is the room's output, volume and recent level in one line;
	// SoundProblem says what's wrong with it ("" when nothing is).
	Sound, SoundDot, SoundProblem string
}

func (s *Server) view(d fleetapi.Device) deviceView {
	v := deviceView{Device: d, Name: deviceName(d), Can: map[string]bool{}}
	since := time.Since(d.LastSeen)
	poll := time.Duration(s.opts.PollSeconds) * time.Second
	switch {
	case d.Live || since < poll*5/2:
		v.Dot, v.StateText = "ok", "Online"
	case since < 10*time.Minute:
		v.Dot, v.StateText = "warn", "Not responding"
	default:
		v.Dot, v.StateText = "bad", "Offline"
	}
	switch {
	case d.ConfigError != "":
		v.Sync, v.SyncDot = "Settings problem", "bad"
	case d.DesiredConfigVersion != "" && d.AppliedConfigVersion != d.DesiredConfigVersion:
		v.Sync, v.SyncDot = "Updating…", "warn"
	default:
		v.Sync, v.SyncDot = "Up to date", "ok"
	}
	for _, c := range d.Capabilities {
		v.Can[c] = true
	}
	if p := d.Presentation; p != nil {
		v.PresProblems = len(p.Problems)
	}
	v.Sound, v.SoundDot, v.SoundProblem = soundView(d.Sound)
	return v
}

// soundView sums up a room's sound: "HDMI · 80% · peak −18 dB", with a
// dot, and the problem if there is one.
func soundView(s *fleetapi.Sound) (line, dot, problem string) {
	if s == nil {
		return "", "", ""
	}
	switch {
	case s.Missing:
		problem = s.Chosen + " isn't connected"
	case s.Error != "":
		problem = s.Error
	case s.Output == "":
		problem = "No sound output"
	}
	parts := []string{}
	if s.Output != "" {
		parts = append(parts, s.Output)
	}
	parts = append(parts, fmt.Sprintf("%d%%", s.Volume))
	dot = "ok"
	switch {
	case s.Peak == nil:
	case *s.Peak <= fleetapi.SoundFloor:
		parts = append(parts, "silent")
	default:
		parts = append(parts, "peak "+strings.Replace(fmt.Sprintf("%d dB", int(math.Round(*s.Peak))), "-", "−", 1))
	}
	if problem != "" {
		dot = "bad"
		parts = append([]string{problem}, parts...)
	}
	return strings.Join(parts, " · "), dot, problem
}

func deviceName(d fleetapi.Device) string {
	switch {
	case d.Label != "":
		return d.Label
	case d.Hostname != "":
		return d.Hostname
	}
	return d.ID
}

func (s *Server) roomLinks(ctx context.Context) ([]roomLink, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,label,status_json,last_seen FROM devices`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []roomLink
	for rows.Next() {
		var d fleetapi.Device
		var st string
		var seen int64
		if err := rows.Scan(&d.ID, &d.Label, &st, &seen); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(st), &d.Status)
		d.LastSeen = time.Unix(seen, 0)
		d.Live = s.hub.live(d.ID)
		v := s.view(d)
		out = append(out, roomLink{ID: d.ID, Name: v.Name, Dot: v.Dot})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, rows.Err()
}

func (s *Server) deviceWithDesired(ctx context.Context, id string) (fleetapi.Device, error) {
	d, err := s.loadDevice(ctx, id)
	if err != nil {
		return d, err
	}
	if _, v, err := s.desiredConfig(ctx, d); err == nil {
		d.DesiredConfigVersion = v
	}
	return d, nil
}

// ---- routes ----

func (s *Server) uiRoutes(mux *http.ServeMux) {
	mux.Handle("GET /ui-static/", http.StripPrefix("/ui-static/", cacheShort(ui.Handler())))
	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /ui/static/", http.StripPrefix("/ui/static/", cacheShort(http.FileServerFS(sub))))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ui/", http.StatusFound) })
	mux.HandleFunc("GET /ui", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ui/", http.StatusFound) })

	mux.HandleFunc("GET /ui/login", s.uiLoginPage)
	mux.HandleFunc("POST /ui/login", s.uiLogin)
	mux.HandleFunc("POST /ui/logout", s.uiLogout)
	mux.HandleFunc("POST /ui/logout-all", s.uiLogoutAll)
	mux.HandleFunc("GET /ui/auth/start", s.oidcStart)
	mux.HandleFunc("GET /ui/auth/callback", s.oidcCallback)

	h := func(p string, f func(http.ResponseWriter, *http.Request, session)) {
		// Cap the body before uiSession reads the CSRF field (which parses
		// the whole form): uploads get the upload cap, all else a small one.
		limit := int64(uiFormLimit)
		switch p {
		case "POST /ui/content":
			limit = maxUpload
		case "PUT /ui/presentations/import":
			limit = roompres.MaxBundle + 64<<20
		}
		mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			ss, ok := s.uiSession(w, r)
			if !ok {
				return
			}
			f(w, r, ss)
		})
	}
	h("GET /ui/{$}", s.uiFleet)
	h("GET /ui/screens", s.uiScreens)
	h("GET /ui/devices/{id}", s.uiDevice)
	h("GET /ui/devices/{id}/preview", func(w http.ResponseWriter, r *http.Request, _ session) { s.previewGet(w, r) })
	h("POST /ui/devices/{id}/command", s.uiCommand)
	h("POST /ui/devices/{id}/info", s.uiDeviceInfo)
	h("POST /ui/devices/{id}/delete", s.uiDeviceDelete)
	h("POST /ui/devices/{id}/links", s.uiLinkCreate)
	h("POST /ui/devices/{id}/links/{lid}/revoke", s.uiLinkRevoke)
	h("POST /ui/devices/{id}/links/revoke-all", s.uiLinkRevokeAll)
	h("GET /ui/links", s.uiLinks)
	h("POST /ui/links/{lid}/revoke", s.uiLinkRevoke)
	h("GET /ui/devices/{id}/settings/{section}", s.uiSettings)
	h("POST /ui/devices/{id}/settings/{section}", s.uiSettingsSave)
	h("GET /ui/devices/{id}/layer", s.uiLayer)
	h("POST /ui/devices/{id}/layer", s.uiLayerSave)
	h("GET /ui/config", s.uiLayer)
	h("POST /ui/config", s.uiLayerSave)
	h("GET /ui/tags", s.uiTags)
	h("POST /ui/tags", s.uiTagCreate)
	h("POST /ui/tags/{name}/delete", s.uiTagDelete)
	h("GET /ui/profiles", s.uiProfiles)
	h("POST /ui/profiles", s.uiProfileCreate)
	h("GET /ui/profiles/{pid}", s.uiLayer)
	h("POST /ui/profiles/{pid}", s.uiLayerSave)
	h("POST /ui/profiles/{pid}/edit", s.uiProfileEdit)
	h("GET /ui/groups", s.oldGroupPage)
	h("GET /ui/groups/{name}", s.oldGroupPage)
	h("GET /ui/tokens", s.uiTokens)
	h("POST /ui/tokens", s.uiTokenCreate)
	h("POST /ui/tokens/{id}/delete", s.uiTokenDelete)
	h("GET /ui/content", s.uiContent)
	h("POST /ui/content", s.uiContentUpload)
	h("POST /ui/content/{name}/delete", s.uiContentDelete)
	h("GET /ui/presentations", s.uiPresentations)
	h("POST /ui/presentations", s.uiPresentationCreate)
	h("GET /ui/presentations/{id}", s.uiPresentation)
	h("GET /ui/presentations/{id}/export", s.uiPresentationExport)
	h("PUT /ui/presentations/import", s.uiPresentationImport)
	h("POST /ui/presentations/{id}", s.uiPresentationEdit)
	h("GET /ui/releases", s.uiReleases)
	h("POST /ui/releases", s.uiReleaseCreate)
	h("POST /ui/rollouts", s.uiRolloutCreate)
	h("POST /ui/rollouts/{id}/{action}", s.uiRolloutAction)
}

const (
	uiFormLimit = 4 << 20   // every UI form but uploads
	maxUpload   = 512 << 20 // content uploads
)

func cacheShort(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		h.ServeHTTP(w, r)
	})
}

// ---- fleet overview ----

func (s *Server) uiFleet(w http.ResponseWriter, r *http.Request, ss session) {
	devs, err := s.listDevices(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	views := make([]deviceView, 0, len(devs))
	counts := map[string]int{}
	for _, d := range devs {
		v := s.view(d)
		views = append(views, v)
		counts[v.Dot]++
		if v.SyncDot != "ok" {
			counts["sync"]++
		}
	}
	sort.Slice(views, func(i, j int) bool { return strings.ToLower(views[i].Name) < strings.ToLower(views[j].Name) })
	p := s.page(r, ss, "Rooms", "devices")
	p.Live = 5
	p.D = map[string]any{"Devices": views, "Counts": counts, "Total": len(views)}
	s.render(w, http.StatusOK, "fleet", p)
}

// presCard is a room's presentation as its page and Screens tile show it.
type presCard struct {
	Problems []string
	Storage  *fleetapi.StorageStatus
	Playing  string
	Paused   bool
	Override string // "Worship, from Sam's link, until 10:00"
	Back     bool   // differs from the schedule: Back to schedule shows
}

func presView(p *fleetapi.PresentationStatus, source string) *presCard {
	if p == nil {
		return nil
	}
	c := &presCard{Playing: p.Playing, Paused: p.Paused, Back: p.Override != "" || p.Paused || p.OwnPlace,
		Problems: p.Problems, Storage: p.Storage}
	// A source picked by hand holds the screen from the schedule.
	if p.Playing != "" && source != "" && source != "Presentation" && source != "Idle" {
		c.Back = true
	}
	if p.Override != "" {
		c.Override = p.Override
		if p.By != "" {
			c.Override += ", from " + byText(p.By)
		}
		if t, err := time.Parse(time.RFC3339, p.Until); err == nil {
			c.Override += ", until " + t.Format("15:04")
		}
	}
	return c
}

type presButton struct{ Action, Label string }

// presButtons are Previous, Pause (or Resume) and Next while a
// presentation plays.
func presButtons(p *fleetapi.PresentationStatus) []presButton {
	if p == nil || p.Playing == "" {
		return nil
	}
	pause := presButton{"pause", "Pause"}
	if p.Paused {
		pause = presButton{"resume", "Resume"}
	}
	return []presButton{{"previous", "Previous"}, pause, {"next", "Next"}}
}

// screenTile is one room on the Screens page.
type screenTile struct {
	deviceView
	HasPreview bool
	PictureAge string
	Next       string // "Worship at Sun 08:00"
	Pres       *presCard
}

// uiScreens shows every room's screen at once. While it's open (its live
// refresh keeps asking) rooms send a preview every glanceSeconds.
func (s *Server) uiScreens(w http.ResponseWriter, r *http.Request, ss session) {
	devs, err := s.listDevices(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	tiles := make([]screenTile, 0, len(devs))
	for _, d := range devs {
		t := screenTile{deviceView: s.view(d)}
		t.NoScreen = d.Display == fleetapi.DisplayNone
		if t.Can[fleetapi.CmdPreview] && !t.NoScreen && t.Dot != "bad" {
			s.hub.glanced(d.ID)
		}
		pv, ok := s.hub.preview(d.ID)
		t.HasPreview = ok && !t.NoScreen
		t.PictureAge = pictureAge(pv.at)
		t.Pres = presView(d.Presentation, d.CurrentSource)
		if p := d.Presentation; p != nil && p.Next != "" {
			t.Next = p.Next
			if at, err := time.Parse(time.RFC3339, p.NextAt); err == nil {
				t.Next += " at " + at.Format("Mon 15:04")
			}
		}
		tiles = append(tiles, t)
	}
	sort.Slice(tiles, func(i, j int) bool { return strings.ToLower(tiles[i].Name) < strings.ToLower(tiles[j].Name) })
	p := s.page(r, ss, "Screens", "screens")
	p.Live = 10
	p.D = map[string]any{"Tiles": tiles, "Every": glanceSeconds}
	s.render(w, http.StatusOK, "screens", p)
}

// ---- device page ----

type sectionLink struct {
	Name, Title, Group string
	HasForm            bool
}

func (s *Server) uiDevice(w http.ResponseWriter, r *http.Request, ss session) {
	s.renderDevice(w, r, ss, "")
}

// renderDevice shows a room's page; newLink is a remote link just made,
// shown once.
func (s *Server) renderDevice(w http.ResponseWriter, r *http.Request, ss session, newLink string) {
	id := r.PathValue("id")
	d, err := s.deviceWithDesired(r.Context(), id)
	if err != nil {
		s.uiFail(w, r, http.StatusNotFound, "That room isn't here any more (it may have been removed).")
		return
	}
	s.hub.watched(id)
	secs, _ := s.deviceSections(r.Context(), id)
	titles := map[string]string{}
	for _, sec := range secs {
		titles[sec.Name] = sec.Title
	}
	cmds, _ := s.recentCommands(r.Context(), id, 8)
	member := map[string]bool{}
	for _, g := range d.Groups {
		member[g] = true
	}
	type tagBox struct {
		Name   string
		Member bool
	}
	var boxes []tagBox
	for _, t := range s.tagNames(r.Context()) {
		boxes = append(boxes, tagBox{t, member[t]})
	}
	allProfiles, _ := s.listProfiles(r.Context())
	mine := profilesFor(allProfiles, d)
	v := s.view(d)
	x := s.deviceExtra(r.Context(), id)
	v.NoScreen = x.Display == displayNone
	v.Problem = d.ConfigError
	if v.Problem == "" {
		v.Problem = x.ConfigError
	}
	p := s.page(r, ss, v.Name, "device:"+id)
	p.Live = 3
	pv, hasPreview := s.hub.preview(id)
	p.D = map[string]any{
		"Dev": v, "SettingsGroups": settingsGroups(secs), "Commands": commandRows(cmds, titles), "Tags": boxes, "Profiles": mine,
		"HasPreview": hasPreview && !v.NoScreen, "PictureAge": pictureAge(pv.at),
		"Settable": v.Can[fleetapi.CmdSetSection] && len(secs) > 0,
		"Addons":   addonRows(d.Addons, titles), "Dashboard": dashboardLinks(d.IPs),
		"Running": runningVersion(d, x), "IdentifySeconds": identifySeconds,
		"RoomPres": s.roomPresentations(r.Context(), d), "Pres": presView(d.Presentation, d.CurrentSource), "PresButtons": presButtons(d.Presentation),
	}
	rr := s.roomRemote(r.Context(), d)
	p.D.(map[string]any)["Remote"] = map[string]any{"On": rr.On, "Links": s.roomLinkRows(r.Context(), d, rr.Zone), "New": newLink,
		"Can": v.Can[fleetapi.CmdPresentation], "Scopes": s.linkScopes(r.Context(), d)}
	s.render(w, http.StatusOK, "device", p)
}

// commandTimeout is how long a click waits for the device's answer.
func commandTimeout(typ string) time.Duration {
	if typ == fleetapi.CmdSetSection {
		return 20 * time.Second
	}
	return 8 * time.Second
}

// outcome turns a command's state into a plain-language result.
func (s *Server) outcome(c commandInfo) (ok, pending bool, msg string) {
	switch c.State {
	case "done":
		if c.Message == "" {
			return true, false, "Done."
		}
		return true, false, c.Message + "."
	case "failed":
		return false, false, "The room couldn't do that: " + c.Message
	case "expired":
		return false, false, c.Message
	}
	if !s.hub.live(c.DeviceID) {
		return false, true, "The room isn't connected right now. It will do this if it reconnects within 2 minutes."
	}
	return false, true, "Sent. The room hasn't finished yet; check back in a moment."
}

// runCommand queues a command for the UI and waits briefly for the answer.
func (s *Server) runCommand(r *http.Request, ss session, id, typ string, args any) (commandInfo, error) {
	c, err := s.EnqueueCommand(r.Context(), id, typ, args, ss.User)
	if err != nil || !s.hub.live(id) {
		return c, err // not connected: no answer is coming soon
	}
	return s.WaitCommand(r.Context(), c.ID, commandTimeout(typ))
}

func (s *Server) uiCommand(w http.ResponseWriter, r *http.Request, ss session) {
	id := r.PathValue("id")
	typ := r.FormValue("type")
	var args any
	switch typ {
	case fleetapi.CmdSelectSource:
		args = fleetapi.SelectSourceArgs{Source: r.FormValue("source")}
	case fleetapi.CmdIdentify:
		args = identifyArgs{Seconds: identifySeconds}
	case fleetapi.CmdPresentation:
		a := fleetapi.PresentationArgs{Action: r.FormValue("action"), ID: r.FormValue("id")}
		switch f := r.FormValue("for"); f {
		case "next":
			a.UntilNext = true
		case "", "0":
		default:
			a.Minutes, _ = strconv.Atoi(f)
		}
		args = a
	}
	c, err := s.runCommand(r, ss, id, typ, args)
	var ok, pending bool
	var msg string
	switch {
	case errors.Is(err, errNoDevice):
		msg = "That room isn't here any more (it may have been removed)."
	case err != nil:
		msg = err.Error()
	default:
		ok, pending, msg = s.outcome(c)
	}
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "pending": pending, "message": msg})
		return
	}
	if ok || pending {
		back(w, r, "/ui/devices/"+id, msg, "")
	} else {
		back(w, r, "/ui/devices/"+id, "", msg)
	}
}

func (s *Server) uiDeviceInfo(w http.ResponseWriter, r *http.Request, ss session) {
	id := r.PathValue("id")
	if _, err := s.loadDevice(r.Context(), id); err != nil {
		s.uiFail(w, r, http.StatusNotFound, "That room isn't here any more (it may have been removed).")
		return
	}
	if err := s.setDeviceLabel(r.Context(), id, r.FormValue("label")); err != nil {
		back(w, r, "/ui/devices/"+id, "", err.Error())
		return
	}
	tags := append(r.Form["tag"], splitTags(r.FormValue("new_tags"))...)
	if err := s.setDeviceGroups(r.Context(), id, tags); err != nil {
		back(w, r, "/ui/devices/"+id, "", capitalize(err.Error())+".")
		return
	}
	for _, t := range tags {
		if validTagName(strings.TrimSpace(t)) {
			s.ensureTag(r.Context(), strings.TrimSpace(t))
		}
	}
	back(w, r, "/ui/devices/"+id, "Saved.", "")
}

func (s *Server) uiDeviceDelete(w http.ResponseWriter, r *http.Request, ss session) {
	id := r.PathValue("id")
	d, err := s.loadDevice(r.Context(), id)
	if err != nil {
		back(w, r, "/ui/", "", "That room was already removed.")
		return
	}
	s.removeDevice(r.Context(), id)
	s.log.Info("device removed", "id", id, "by", ss.User)
	back(w, r, "/ui/", "Removed "+deviceName(d)+". To add it back, give it a new joining code (Add a room).", "")
}

// ---- device settings (live, through the command channel) ----

func (s *Server) settingsSection(r *http.Request) (deviceView, fleetapi.SectionSchema, error) {
	d, err := s.deviceWithDesired(r.Context(), r.PathValue("id"))
	if err != nil {
		return deviceView{}, fleetapi.SectionSchema{}, err
	}
	secs, err := s.deviceSections(r.Context(), d.ID)
	if err != nil {
		return deviceView{}, fleetapi.SectionSchema{}, err
	}
	for _, sec := range secs {
		if sec.Name == r.PathValue("section") {
			return s.view(d), sec, nil
		}
	}
	return s.view(d), fleetapi.SectionSchema{}, errors.New("no such settings")
}

// managedKeys lists the keys of a section that the fleet config (global,
// group or device layer) sets for this device.
func (s *Server) managedKeys(ctx context.Context, d fleetapi.Device, section string) []string {
	b, _, err := s.desiredConfig(ctx, d)
	if err != nil {
		return nil
	}
	var doc map[string]map[string]any
	if json.Unmarshal(b, &doc) != nil {
		return nil
	}
	return sortedKeysAny(doc[section])
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request, ss session, status int, dv deviceView, sec fleetapi.SectionSchema, vals map[string]any, errs ui.FieldErrors, errMsg string) {
	p := s.page(r, ss, sec.Title, "device:"+dv.ID)
	p.Error = errMsg
	d := map[string]any{"Dev": dv, "Sec": sec, "Managed": s.managedKeys(r.Context(), dv.Device, sec.Name)}
	if ff := formFields(sec.Fields); len(sec.Fields) > 0 {
		d["Fields"] = ui.Views("", ff, vals, errs)
		d["Hidden"] = len(ff) < len(sec.Fields)
	} else {
		b, _ := json.MarshalIndent(vals, "", "  ")
		d["JSON"] = string(b)
	}
	p.D = d
	s.render(w, status, "settings", p)
}

func (s *Server) uiSettings(w http.ResponseWriter, r *http.Request, ss session) {
	dv, sec, err := s.settingsSection(r)
	if err != nil {
		s.uiFail(w, r, http.StatusNotFound, "This room hasn't reported those settings.")
		return
	}
	s.hub.watched(dv.ID)
	s.settingsPage(w, r, ss, http.StatusOK, dv, sec, sec.Values, nil, "")
}

func (s *Server) uiSettingsSave(w http.ResponseWriter, r *http.Request, ss session) {
	dv, sec, err := s.settingsSection(r)
	if err != nil {
		s.uiFail(w, r, http.StatusNotFound, "This room hasn't reported those settings.")
		return
	}
	var send, show map[string]any
	if len(sec.Fields) > 0 {
		ff := formFields(sec.Fields)
		if len(ff) == 0 {
			s.settingsPage(w, r, ss, http.StatusBadRequest, dv, sec, sec.Values, nil, "These settings can only be changed on the room's own dashboard.")
			return
		}
		var errs ui.FieldErrors
		send, show, errs = parseSettingsForm(ff, sec.Values, r.PostForm)
		if errs != nil {
			s.settingsPage(w, r, ss, http.StatusBadRequest, dv, sec, show, errs, errorSummary(errs))
			return
		}
	} else if err := json.Unmarshal([]byte(r.FormValue("json")), &send); err != nil || send == nil {
		s.settingsPage(w, r, ss, http.StatusBadRequest, dv, sec, sec.Values, nil, "That isn't valid JSON. It must be one object in curly braces, like {\"name\": \"Hall\"}.")
		return
	} else {
		show = send
	}
	c, err := s.runCommand(r, ss, dv.ID, fleetapi.CmdSetSection, fleetapi.SetSectionArgs{Section: sec.Name, Values: send})
	if err != nil {
		s.settingsPage(w, r, ss, http.StatusBadRequest, dv, sec, show, nil, err.Error())
		return
	}
	ok, pending, msg := s.outcome(c)
	switch {
	case ok:
		back(w, r, "/ui/devices/"+dv.ID, sec.Title+": saved. The room is using the new settings.", "")
	case pending:
		back(w, r, "/ui/devices/"+dv.ID, sec.Title+": "+msg, "")
	default:
		s.settingsPage(w, r, ss, http.StatusBadRequest, dv, sec, show, nil, "The room didn't accept these settings: "+msg)
	}
}

// ---- groups ----

// ---- config layers (global, group, device) ----

type layerSection struct {
	Name, Title string
	Fields      []layerField
	SetCount    int
	Extra       []string // keys set in the layer that the form doesn't cover
	Open        bool
}

// layerRetry is a rejected layer form, shown again as submitted.
type layerRetry struct {
	vals map[string]map[string]any
	on   map[string]map[string]bool
	errs map[string]ui.FieldErrors
}

type layerTarget struct {
	Kind    string // global, profile, device
	Title   string
	Intro   string
	Action  string
	Back    string
	Nav     string
	Exists  bool
	Raw     json.RawMessage
	Profile profile // Kind profile
}

func (s *Server) layerTarget(r *http.Request) (layerTarget, error) {
	ctx := r.Context()
	switch {
	case r.PathValue("pid") != "":
		p, err := s.loadProfile(ctx, r.PathValue("pid"))
		if err != nil {
			return layerTarget{}, err
		}
		return layerTarget{Kind: "profile", Title: "Profile: " + p.Name, Action: "/ui/profiles/" + p.ID, Back: "/ui/profiles", Nav: "profiles",
			Intro:  "These settings apply to the rooms below and win over every-room settings. A room's own settings win over its profiles.",
			Exists: true, Raw: p.Config, Profile: p}, nil
	case r.PathValue("id") != "":
		d, err := s.loadDevice(ctx, r.PathValue("id"))
		if err != nil {
			return layerTarget{}, err
		}
		return layerTarget{Kind: "device", Title: deviceName(d) + ": fleet settings", Action: "/ui/devices/" + d.ID + "/layer", Back: "/ui/devices/" + d.ID,
			Nav: "device:" + d.ID, Exists: true, Raw: d.Config,
			Intro: "These apply to this room only and take priority over profiles and every-room settings. The room picks up changes within a minute."}, nil
	}
	g, err := s.globalConfig(ctx)
	return layerTarget{Kind: "global", Title: "Settings for every room", Action: "/ui/config", Back: "/ui/", Nav: "config", Exists: true, Raw: g,
		Intro: "Settings here apply to every room. Profiles and a room's own settings can override them. The rooms pick up changes within a minute."}, err
}

func layerMap(raw json.RawMessage) map[string]map[string]any {
	out := map[string]map[string]any{}
	var m map[string]json.RawMessage
	json.Unmarshal(raw, &m)
	for k, v := range m {
		var sec map[string]any
		if json.Unmarshal(v, &sec) == nil && sec != nil {
			out[k] = sec
		}
	}
	return out
}

// maskLayer hides secrets for the JSON view; unmaskLayer puts the stored
// ones back for values left masked.
func maskLayer(raw json.RawMessage, known map[string]fleetapi.SectionSchema) map[string]any {
	var doc map[string]any
	json.Unmarshal(raw, &doc)
	if doc == nil {
		doc = map[string]any{}
	}
	for name, v := range doc {
		if sec, ok := v.(map[string]any); ok {
			fleetapi.MaskValues(sec, known[name].Fields)
		}
	}
	return doc
}

func unmaskLayer(doc map[string]any, old json.RawMessage) {
	var prev map[string]any
	json.Unmarshal(old, &prev)
	for name, v := range doc {
		sec, ok := v.(map[string]any)
		if !ok {
			continue
		}
		psec, _ := prev[name].(map[string]any)
		for k, x := range sec {
			if x == fleetapi.Masked {
				if pv, ok := psec[k]; ok {
					sec[k] = pv
				} else {
					delete(sec, k)
				}
			}
		}
	}
}

func (s *Server) uiLayer(w http.ResponseWriter, r *http.Request, ss session) {
	t, err := s.layerTarget(r)
	if err != nil {
		s.uiFail(w, r, http.StatusNotFound, "Not found.")
		return
	}
	s.layerPage(w, r, ss, http.StatusOK, t, t.Raw, nil, "")
}

func (s *Server) layerPage(w http.ResponseWriter, r *http.Request, ss session, status int, t layerTarget, raw json.RawMessage, retry *layerRetry, errMsg string) {
	known, _ := s.knownSections(r.Context())
	layer := layerMap(raw)
	var secs []layerSection
	for _, ks := range known {
		ff := formFields(ks.Fields)
		if len(ff) == 0 {
			continue
		}
		vals := layer[ks.Name]
		var errs ui.FieldErrors
		var on map[string]bool
		if retry != nil && retry.on[ks.Name] != nil {
			vals, errs, on = retry.vals[ks.Name], retry.errs[ks.Name], retry.on[ks.Name]
		}
		ls := layerSection{Name: ks.Name, Title: ks.Title, Fields: layerFields(t.Kind, ks.Name, ff, vals, errs, on), Open: len(errs) > 0}
		covered := map[string]bool{}
		for _, f := range ff {
			covered[f.Key] = true
		}
		for _, f := range ls.Fields {
			if f.On {
				ls.SetCount++
			}
		}
		for k := range layer[ks.Name] {
			if !covered[k] {
				ls.Extra = append(ls.Extra, k)
			}
		}
		ls.Open = ls.Open || ls.SetCount > 0
		sort.Strings(ls.Extra)
		secs = append(secs, ls)
	}
	sort.Slice(secs, func(i, j int) bool { return secs[i].Title < secs[j].Title })
	b, _ := json.MarshalIndent(maskLayer(raw, known), "", "  ")
	p := s.page(r, ss, t.Title, t.Nav)
	if errMsg != "" {
		p.Error = errMsg
	}
	d := map[string]any{"T": t, "Sections": secs, "JSON": string(b), "NoSchema": len(known) == 0}
	d["Pres"], _ = s.listPresentations(r.Context())
	d["PresSet"], d["PresID"] = false, ""
	var sched []roompres.Entry
	if sec, ok := layer["presentation"]; ok {
		d["PresSet"] = true
		d["PresID"], _ = sec["playing"].(string)
		sched = layerChoice(map[string]any{"presentation": sec}).Schedule
	}
	d["Sched"] = schedRows(sched)
	d["Days"] = weekDays
	if t.Kind == "profile" {
		d["Targets"] = s.profileTargets(r.Context(), t.Profile)
	}
	p.D = d
	s.render(w, status, "layer", p)
}

func (s *Server) uiLayerSave(w http.ResponseWriter, r *http.Request, ss session) {
	t, err := s.layerTarget(r)
	if err != nil {
		s.uiFail(w, r, http.StatusNotFound, "Not found.")
		return
	}
	var doc map[string]any
	if r.FormValue("mode") == "json" {
		if err := json.Unmarshal([]byte(r.FormValue("json")), &doc); err != nil || doc == nil {
			s.layerPage(w, r, ss, http.StatusBadRequest, t, t.Raw, nil, "That isn't valid JSON. It must be one object in curly braces, with one entry per settings section.")
			return
		}
		unmaskLayer(doc, t.Raw)
	} else {
		known, _ := s.knownSections(r.Context())
		json.Unmarshal(t.Raw, &doc)
		if doc == nil {
			doc = map[string]any{}
		}
		if r.PostForm.Has("presentation") {
			sec, msg := s.presentationForm(r)
			if msg != "" {
				s.layerPage(w, r, ss, http.StatusBadRequest, t, t.Raw, nil, msg)
				return
			}
			if sec == nil {
				delete(doc, "presentation")
			} else {
				doc["presentation"] = sec
			}
		}
		retry := &layerRetry{vals: map[string]map[string]any{}, on: map[string]map[string]bool{}, errs: map[string]ui.FieldErrors{}}
		var msgs []string
		for _, ks := range known {
			ff := formFields(ks.Fields)
			if len(ff) == 0 || !r.PostForm.Has("sec|"+ks.Name) {
				continue
			}
			sec, _ := doc[ks.Name].(map[string]any)
			if sec == nil {
				sec = map[string]any{}
			}
			shown, errs := applyLayerForm(sec, ks.Name, ff, r.PostForm)
			_, retry.on[ks.Name] = tickedFields(ks.Name, ff, r.PostForm)
			retry.vals[ks.Name] = shown
			if errs != nil {
				retry.errs[ks.Name] = errs
				msgs = append(msgs, sectionErrorText(ks.Title, errs))
			}
			if len(sec) == 0 {
				delete(doc, ks.Name)
			} else {
				doc[ks.Name] = sec
			}
		}
		if len(msgs) > 0 {
			s.layerPage(w, r, ss, http.StatusBadRequest, t, t.Raw, retry, "Nothing was saved. "+strings.Join(msgs, " "))
			return
		}
	}
	raw, _ := json.Marshal(doc)
	switch t.Kind {
	case "global":
		err = s.saveGlobal(r.Context(), raw)
	case "profile":
		p := t.Profile
		p.Config = raw
		_, err = s.saveProfile(r.Context(), p)
	case "device":
		_, err = s.db.ExecContext(r.Context(), `UPDATE devices SET config_json=? WHERE id=?`, string(raw), r.PathValue("id"))
	}
	if err != nil {
		s.layerPage(w, r, ss, http.StatusBadRequest, t, t.Raw, nil, err.Error())
		return
	}
	s.log.Info("fleet settings changed", "layer", t.Kind, "target", r.PathValue("pid")+r.PathValue("id"), "by", ss.User)
	back(w, r, t.Action, "Saved. Rooms pick up the change within a minute.", "")
}

// ---- enrollment ----

func (s *Server) uiTokens(w http.ResponseWriter, r *http.Request, ss session) {
	s.tokensPage(w, r, ss, "", "")
}

func (s *Server) tokensPage(w http.ResponseWriter, r *http.Request, ss session, newTok, errMsg string) {
	t, err := s.listTokensData(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	gs := s.tagNames(r.Context())
	p := s.page(r, ss, "Add a room", "tokens")
	if errMsg != "" {
		p.Error = errMsg
	}
	url := s.opts.PublicURL
	if url == "" {
		url = "http://" + r.Host
		if r.TLS != nil {
			url = "https://" + r.Host
		}
	}
	p.D = map[string]any{"Tokens": t, "New": newTok, "Tags": gs, "URL": url, "Now": time.Now()}
	s.render(w, http.StatusOK, "tokens", p)
}

func (s *Server) uiTokenDelete(w http.ResponseWriter, r *http.Request, ss session) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	ok, err := s.deleteToken(r.Context(), id)
	if err != nil {
		s.internal(w, err)
		return
	}
	if !ok {
		back(w, r, "/ui/tokens", "", "That joining code was already removed.")
		return
	}
	s.log.Info("enrollment token revoked", "id", id, "by", ss.User)
	back(w, r, "/ui/tokens", "Joining code removed. Rooms that already joined with it are not affected.", "")
}

func (s *Server) uiTokenCreate(w http.ResponseWriter, r *http.Request, ss session) {
	groups := append(r.Form["tag"], splitTags(r.FormValue("new_tags"))...)
	for _, g := range groups {
		if !validTagName(g) {
			s.tokensPage(w, r, ss, "", fmt.Sprintf("Tag %q: use letters, numbers, spaces, - _ or . (64 at most).", g))
			return
		}
	}
	for _, g := range groups {
		s.ensureTag(r.Context(), g)
	}
	exp := r.FormValue("expires_in")
	if exp == "never" {
		exp = ""
	}
	info, err := s.CreateEnrollmentToken(r.Context(), tokenReq{
		Label: strings.TrimSpace(r.FormValue("label")), Reusable: r.FormValue("reusable") == "on",
		Groups: groups, ExpiresIn: exp,
	})
	if err != nil {
		s.tokensPage(w, r, ss, "", err.Error())
		return
	}
	s.log.Info("enrollment token created", "id", info.ID, "by", ss.User)
	s.tokensPage(w, r, ss, info.Token, "")
}

// ---- content ----

func (s *Server) uiContent(w http.ResponseWriter, r *http.Request, ss session) {
	c, err := s.listContent(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	p := s.page(r, ss, "Content", "content")
	p.D = c
	s.render(w, http.StatusOK, "content", p)
}

func (s *Server) uiContentUpload(w http.ResponseWriter, r *http.Request, ss session) {
	f, hdr, err := r.FormFile("file")
	if err != nil {
		back(w, r, "/ui/content", "", "Choose a file to upload (512 MB at most).")
		return
	}
	defer f.Close()
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = filepath.Base(hdr.Filename)
	}
	if !validContentName(name) {
		back(w, r, "/ui/content", "", "That file name can't be used. Avoid slashes and leading dots.")
		return
	}
	if _, err := s.storeContent(r.Context(), name, hdr.Header.Get("Content-Type"), f); err != nil {
		s.internal(w, err)
		return
	}
	back(w, r, "/ui/content", "Uploaded "+name+".", "")
}

func (s *Server) uiContentDelete(w http.ResponseWriter, r *http.Request, ss session) {
	n := r.PathValue("name")
	if !validContentName(n) {
		back(w, r, "/ui/content", "", "Bad file name.")
		return
	}
	s.db.ExecContext(r.Context(), `DELETE FROM content WHERE name=?`, n)
	os.Remove(filepath.Join(s.opts.ContentDir, n))
	back(w, r, "/ui/content", "Deleted "+n+".", "")
}

// ---- releases & rollouts ----

func (s *Server) uiReleases(w http.ResponseWriter, r *http.Request, ss session) {
	rel, err := s.listReleases(r.Context())
	ro, err2 := s.loadRollouts(r.Context(), "")
	if err := errors.Join(err, err2); err != nil {
		s.internal(w, err)
		return
	}
	devs, _ := s.listDevices(r.Context())
	members := map[string]int{}
	for _, d := range devs {
		for _, g := range d.Groups {
			members[g]++
		}
	}
	type groupOpt struct {
		Name  string
		Rooms int
	}
	var gopts []groupOpt
	for g, n := range members {
		gopts = append(gopts, groupOpt{g, n})
	}
	sort.Slice(gopts, func(i, j int) bool { return gopts[i].Name < gopts[j].Name })
	views := make([]rolloutView, 0, len(ro))
	for _, x := range ro {
		views = append(views, s.rolloutView(r.Context(), x, len(devs), members))
	}
	p := s.page(r, ss, "Software updates", "releases")
	p.D = map[string]any{"Releases": rel, "Rollouts": views, "Groups": gopts, "AllRooms": len(devs)}
	s.render(w, http.StatusOK, "releases", p)
}

// rolloutView is a rollout as the releases page shows it.
type rolloutView struct {
	rollout
	Target                         int // rooms in its group (or all rooms)
	Done, Failed, Waiting, Skipped int
	StateText, StateDot            string
	NextPct                        int // share of rooms the next stage reaches; 0 on the last
	Rooms                          []rolloutRoom
}

// rolloutRoom is a room that didn't update, and why.
type rolloutRoom struct {
	Name, Why string
	Skipped   bool
}

func (s *Server) rolloutView(ctx context.Context, x rollout, all int, members map[string]int) rolloutView {
	v := rolloutView{rollout: x, Target: all, Done: x.Counts["succeeded"], Failed: x.Counts["failed"],
		Waiting: x.Counts["pending"], Skipped: x.Counts["skipped"]}
	if x.Group != "" {
		v.Target = members[x.Group]
	}
	if n := len(x.Stages); n > 0 && v.Stage >= n {
		v.Stage = n - 1 // advanced past the end before advances were checked
	}
	switch x.State {
	case "active":
		v.StateText, v.StateDot = "Updating", "info"
	case "done":
		v.StateText, v.StateDot = "Finished", "ok"
	case "superseded":
		v.StateText, v.StateDot = "Replaced", ""
	default:
		v.StateText, v.StateDot = "Stopped", "bad"
	}
	if v.Stage+1 < len(x.Stages) {
		v.NextPct = x.Stages[v.Stage+1]
	}
	rows, err := s.db.QueryContext(ctx, `SELECT u.status,u.error,COALESCE(d.label,''),COALESCE(d.status_json,'{}'),u.device_id
		FROM update_results u LEFT JOIN devices d ON d.id=u.device_id
		WHERE u.rollout_id=? AND u.status IN ('failed','skipped') ORDER BY u.status, u.device_id LIMIT 50`, x.ID)
	if err != nil {
		return v
	}
	defer rows.Close()
	for rows.Next() {
		var st, why, label, sj, id string
		if rows.Scan(&st, &why, &label, &sj, &id) != nil {
			continue
		}
		d := fleetapi.Device{ID: id, Label: label}
		json.Unmarshal([]byte(sj), &d.Status)
		r := rolloutRoom{Name: deviceName(d), Why: why, Skipped: st == "skipped"}
		if r.Skipped {
			r.Why = skippedText
		} else if r.Why == "" {
			r.Why = "the update didn't work"
		}
		v.Rooms = append(v.Rooms, r)
	}
	return v
}

func (s *Server) uiReleaseCreate(w http.ResponseWriter, r *http.Request, ss session) {
	x := release{Version: strings.TrimSpace(r.FormValue("version")), BundleURL: strings.TrimSpace(r.FormValue("bundle_url")),
		SHA256: strings.TrimSpace(r.FormValue("sha256")), Notes: r.FormValue("notes"), CreatedAt: s.now()}
	if err := validRelease(&x); err != nil {
		msg := "An update needs a version number and a download link starting with https://."
		if strings.Contains(err.Error(), "sha256") {
			msg = "The checksum must be 64 letters and numbers (a SHA-256), or left empty."
		}
		back(w, r, "/ui/releases", "", msg)
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `INSERT INTO releases(version,bundle_url,sha256,notes,created_at) VALUES(?,?,?,?,?)`,
		x.Version, x.BundleURL, x.SHA256, x.Notes, x.CreatedAt.Unix()); err != nil {
		s.internal(w, err)
		return
	}
	back(w, r, "/ui/releases", "Update "+x.Version+" added. Choose \"Update rooms\" to install it.", "")
}

func (s *Server) uiRolloutCreate(w http.ResponseWriter, r *http.Request, ss session) {
	relID, _ := strconv.ParseInt(r.FormValue("release_id"), 10, 64)
	var stages []int
	switch r.FormValue("plan") {
	case "all":
		stages = []int{100}
	case "custom":
		for _, p := range splitList(strings.ReplaceAll(r.FormValue("stages"), "%", "")) {
			n, err := strconv.Atoi(p)
			if err != nil {
				back(w, r, "/ui/releases", "", "Steps must be percentages like 10, 50, 100.")
				return
			}
			stages = append(stages, n)
		}
	}
	if len(stages) == 0 {
		stages = []int{10, 50, 100}
	}
	if !validStages(stages) {
		back(w, r, "/ui/releases", "", "Steps must go up and end at 100 or less, like 10, 50, 100.")
		return
	}
	thr, err := strconv.ParseFloat(r.FormValue("failure_threshold"), 64)
	if err != nil || thr <= 0 || thr > 100 {
		thr = 20
	}
	var one int
	if err := s.db.QueryRowContext(r.Context(), `SELECT 1 FROM releases WHERE id=?`, relID).Scan(&one); err != nil {
		back(w, r, "/ui/releases", "", "Pick an update first.")
		return
	}
	if _, err := s.startRollout(r.Context(), relID, r.FormValue("group"), stages, thr/100); err != nil {
		s.internal(w, err)
		return
	}
	back(w, r, "/ui/releases", "Updating started. Rooms pick it up within a minute; their screens restart during the update.", "")
}

// rolloutEnded completes "That update has already …" for a rollout's state.
var rolloutEnded = map[string]string{"done": "finished", "halted": "been stopped", "superseded": "been replaced by a newer one"}

func (s *Server) uiRolloutAction(w http.ResponseWriter, r *http.Request, ss session) {
	id := r.PathValue("id")
	x, err := s.loadRollouts(r.Context(), "WHERE r.id=?", id)
	if err != nil || len(x) == 0 {
		back(w, r, "/ui/releases", "", "That update isn't here any more.")
		return
	}
	ro := x[0]
	switch r.PathValue("action") {
	case "advance":
		if ro.State != "active" {
			back(w, r, "/ui/releases", "", "That update has already "+rolloutEnded[ro.State]+".")
			return
		}
		ok, err := s.advance(r.Context(), ro)
		if err != nil {
			s.internal(w, err)
			return
		}
		if !ok {
			back(w, r, "/ui/releases", "", "That update changed meanwhile. Check it and try again.")
			return
		}
		back(w, r, "/ui/releases", "Moved on: more rooms start updating within a minute.", "")
	case "halt":
		s.db.ExecContext(r.Context(), `UPDATE rollouts SET state='halted' WHERE id=?`, ro.ID)
		back(w, r, "/ui/releases", "Stopped. Rooms that already updated keep the new version.", "")
	default:
		back(w, r, "/ui/releases", "", "Unknown action.")
	}
}

// ---- content storage (shared with the API) ----

// storeContent writes an upload atomically into ContentDir and records it.
func (s *Server) storeContent(ctx context.Context, name, ctype string, r io.Reader) (contentInfo, error) {
	tmp, err := os.CreateTemp(s.opts.ContentDir, ".upload-*")
	if err != nil {
		return contentInfo{}, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return contentInfo{}, err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(s.opts.ContentDir, name)); err != nil {
		return contentInfo{}, err
	}
	if ctype == "" || ctype == "application/octet-stream" {
		ctype = mimeByName(name)
	}
	info := contentInfo{Name: name, Size: n, SHA256: hex.EncodeToString(h.Sum(nil)), ContentType: ctype, URL: contentURL(name), UploadedAt: s.now()}
	_, err = s.db.ExecContext(ctx, `INSERT INTO content(name,size,sha256,content_type,uploaded_at,media_json) VALUES(?,?,?,?,?,'')
		ON CONFLICT(name) DO UPDATE SET size=excluded.size, sha256=excluded.sha256, content_type=excluded.content_type, uploaded_at=excluded.uploaded_at, media_json=''`,
		info.Name, info.Size, info.SHA256, info.ContentType, info.UploadedAt.Unix())
	if err == nil {
		info.Media = s.saveMediaInfo(ctx, name, ctype)
	}
	return info, err
}

func mimeByName(n string) string {
	switch strings.ToLower(filepath.Ext(n)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	case ".pdf":
		return "application/pdf"
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".webm":
		return "video/webm"
	case ".json":
		return "application/json"
	}
	return "application/octet-stream"
}

func sortedKeysAny(m map[string]any) []string {
	k := make([]string, 0, len(m))
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}
