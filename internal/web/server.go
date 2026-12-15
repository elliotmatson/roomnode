// Package web serves the roomnode device dashboard and its JSON API.
//
// Pages are rendered with html/template from embedded files and use the
// shared look in internal/ui (served at /ui-static/). A small script
// (/static/app.js) refreshes the overview and adds conveniences; every
// page still works without it.
//
// Pages are grouped in top tabs (each tab's pages are a second row):
//
//	Status        what's on screen (live preview), source tiles, and cards
//	              for AirPlay, running services, orchestrator and device
//	Screen        Sources, AirPlay, Web page, Slides, NDI, Idle screen,
//	              Screen output, Media (pageSpec.Nav "Display")
//	Services      one list of add-ons (on, then off), then a page per
//	              add-on: its state in the page head, settings below
//	Device        General (name, time zone), Network, Updates,
//	              Orchestrator, Password, Restart: settings you change
//	Diagnostics   read-only health: screen, players, system load, logs,
//	              each section's raw status
//
// Every settings page is a form built by ui.Views from the section's
// config.Field list and read back with ui.Parse.
//
// JSON API (all require a session; unsafe methods need X-CSRF-Token):
//
//	GET  /api/session              {"user", "csrf_token"}
//	GET  /api/overview             live overview data (polled by the page)
//	GET  /api/screen.jpg           a small screenshot of the TV
//	GET  /api/audio/level          {"left","right" dBFS, "live", "error"}
//	GET  /api/sections             [{name,title,fields,value,status}]
//	GET  /api/sections/{name}      {name,title,fields,value,status}
//	PUT  /api/sections/{name}      body = section JSON -> Store.Set
//	GET  /api/config               whole document (no secrets)
//	PUT  /api/config               full or partial document -> Store.Import
//	GET  /api/sources              {"sources": [...], "status": {...}}
//	POST /api/select               {"name": "..."} (or "sourceName")
//	POST /api/identify
package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/audio"
	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/display"
	"github.com/elliotmatson/roomnode/internal/media"
	"github.com/elliotmatson/roomnode/internal/osupdate"
	"github.com/elliotmatson/roomnode/internal/presentation"
	"github.com/elliotmatson/roomnode/internal/remote"
	"github.com/elliotmatson/roomnode/internal/screen"
	"github.com/elliotmatson/roomnode/internal/sources"
	"github.com/elliotmatson/roomnode/internal/store"
	"github.com/elliotmatson/roomnode/internal/sysconf"
	"github.com/elliotmatson/roomnode/internal/ui"
)

// DefaultAddr is the dashboard's default listen address.
const DefaultAddr = ":80"

const maxBody = 1 << 20

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// InfoRow is one label/value line.
type InfoRow struct{ Label, Value string }

// DeviceInfo describes the device.
type DeviceInfo struct {
	Hostname string
	Version  string
	System   SystemInfo
	Rows     []InfoRow // extra lines for the Device page (model, serial…)
}

// Options configures a Server. Store, Auth and Sources are required; the
// Auth must also be registered in the Store (it is the "auth" section).
// Every func may be nil; the matching feature is then hidden.
type Options struct {
	Store   *store.Store
	Auth    *auth.Auth
	Sources *sources.Manager
	// Device is called per page view; nil shows only "roomnode".
	Device func() DeviceInfo
	// Identify shows something on the TV so a person can find the box.
	Identify func() error
	// BootLog returns the system log of this start, or of the one before
	// (to read why an update failed and rolled back); nil hides it.
	BootLog func(ctx context.Context, previous bool) ([]byte, error)
	// Updates lists and installs software updates; nil hides them.
	Updates *osupdate.Manager
	// Media is the picture library (presentations' pictures, logos,
	// backgrounds); nil turns off uploads.
	Media *media.Library
	// Presentations lists the room's presentations and edits its own; nil
	// hides the Presentations page.
	Presentations Presentations
	// NDIReady reports whether NDI's software is installed. Until it is,
	// picking an NDI source opens the NDI page to accept the license
	// instead of failing. nil: not checked.
	NDIReady func() bool
	// AirPlay reports the AirPlay receiver (name, code, connected device).
	AirPlay func() display.AirPlayInfo
	// Screen returns a small JPEG of what is on the TV.
	Screen func(ctx context.Context) ([]byte, error)
	// Level returns the room's sound level (audio.Meter). nil: no meter.
	Level func() audio.Level
	// RestartDisplay restarts the screen's players; Reboot restarts the
	// device; RefreshSources looks for NDI sources again.
	RestartDisplay func() error
	Reboot         func() error
	RefreshSources func()
	// NDIAddrs gives the address ("ip:port") of each NDI source found.
	NDIAddrs func() map[string]string
	// NDIInfo says, for each listed NDI source, its address, whether it's
	// online, and when it was last seen. ForgetNDI drops a remembered
	// source ("" for every offline one). Without them, sources aren't
	// shown as offline and can't be forgotten.
	NDIInfo   func() map[string]NDISource
	ForgetNDI func(name string)
	// NetworkPending reports new network settings waiting to be confirmed
	// (and until when); ConfirmNetwork keeps them. nil: not offered.
	NetworkPending func() (time.Time, bool)
	ConfirmNetwork func() bool
	// Remote carries out the presentation controls (Previous, Pause, Next,
	// Back to schedule); nil hides them.
	Remote func(remote.Action) error
	// Phone is the phone remote served at /remote/ (paired phones).
	Phone *PhoneRemote
	// Share is Nearby rooms: copying presentations and settings between
	// rooms on the same network.
	Share *Share
	// Zones lists the time zones setup offers; empty hides the choice.
	Zones []string
	// AllowedHosts are extra host names the dashboard answers to (besides
	// IP addresses, local names and this device's hostname); other Host
	// headers are refused, which stops DNS rebinding.
	AllowedHosts []string
	Log          *slog.Logger
}

// Server is the dashboard.
type Server struct {
	o       Options
	log     *slog.Logger
	pages   map[string]*template.Template
	setupMu sync.Mutex

	// pairMu guards pairing: the nearby room this one asked for a code.
	pairMu  sync.Mutex
	pairing *sharePairing
}

// New returns a Server.
func New(o Options) (*Server, error) {
	if o.Store == nil || o.Auth == nil || o.Sources == nil {
		return nil, errors.New("web: Store, Auth and Sources are required")
	}
	if _, ok := o.Store.Section(o.Auth.Name()); !ok {
		return nil, errors.New(`web: the auth section must be registered in the store`)
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	s := &Server{o: o, log: o.Log, pages: map[string]*template.Template{}}
	funcs := template.FuncMap{"join": strings.Join, "vercmp": osupdate.Compare, "kindLabel": kindLabel, "itoa": itoa, "logLevel": logLevel, "ndiName": ndiName, "hasNDI": hasNDI,
		"inc":   func(i int) int { return i + 1 },
		"dec":   func(i int) int { return i - 1 },
		"add":   func(a, b int) int { return a + b },
		"mul":   func(a, b int) int { return a * b },
		"hours": func() []int { return []int{0, 3, 6, 9, 12, 15, 18, 21, 24} },
		"dict": func(kv ...any) map[string]any {
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			return m
		}}
	for _, p := range []string{"login", "setup", "overview", "page", "error", "services", "diagnostics"} {
		t, err := ui.Templates(template.New("").Funcs(funcs))
		if err == nil {
			t, err = t.ParseFS(templateFS, "templates/layout.html", "templates/parts.html", "templates/"+p+".html")
		}
		if err != nil {
			return nil, fmt.Errorf("web: template %s: %w", p, err)
		}
		s.pages[p] = t
	}
	return s, nil
}

// Handler returns the dashboard's http.Handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.Handle("GET /ui-static/", http.StripPrefix("/ui-static/", ui.Handler()))

	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("GET /setup", s.setupPage)
	mux.HandleFunc("POST /setup", s.setupSubmit)

	prot := http.NewServeMux()
	prot.HandleFunc("POST /logout", s.logout)
	prot.HandleFunc("GET /{$}", s.overview)
	prot.HandleFunc("GET /services", s.servicesPage)
	prot.HandleFunc("GET /diagnostics", s.diagnosticsPage)
	for _, p := range []string{"/display/{group}", "/settings/{name}", "/system", "/system/network", "/system/updates", "/system/password", "/system/restart"} {
		prot.HandleFunc("GET "+p, s.specPage)
		prot.HandleFunc("POST "+p, s.specSubmit)
	}
	prot.HandleFunc("GET /sections/{name}", s.oldSectionPage)
	// Media's pictures moved to the Presentations and Idle screen pages;
	// Slides became Presentations.
	for _, old := range []string{"/display/media", "/display/slides"} {
		prot.HandleFunc("GET "+old, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, presentationsPath, http.StatusMovedPermanently)
		})
	}
	prot.HandleFunc("POST "+presentationsPath, s.presentationsSubmit)
	prot.HandleFunc("GET "+presentationsPath+"/{id}", s.localPresentationPage)
	prot.HandleFunc("POST "+presentationsPath+"/{id}", s.localPresentationSubmit)
	prot.HandleFunc("GET "+presentationsPath+"/{id}/export", s.presentationExport)
	prot.HandleFunc("PUT "+presentationsPath+"/import", s.presentationImport)
	prot.HandleFunc("GET /presentations/media/{sum}", s.presentationMedia)
	prot.HandleFunc("POST /select", s.selectSubmit)
	prot.HandleFunc("POST /identify", s.identifySubmit)
	prot.HandleFunc("POST /presentation", s.presentationSubmit)
	prot.HandleFunc("POST "+phonePath+"/pair", s.phonePairSubmit)
	s.phoneRoutes(mux)
	s.shareRoutes(mux)
	s.shareProtRoutes(prot)
	prot.HandleFunc("POST /refresh", s.refreshSubmit)
	prot.HandleFunc("POST /ndi/forget", s.forgetNDISubmit)
	prot.HandleFunc("POST /system/network/confirm", s.confirmNetworkSubmit)
	prot.HandleFunc("POST /tailscale/connect", s.tailscaleConnect)
	prot.HandleFunc("POST /tailscale/disconnect", s.tailscaleDisconnect)
	prot.HandleFunc("POST /media/upload", s.mediaUpload)
	prot.HandleFunc("POST /system/update", s.updateSubmit)
	prot.HandleFunc("GET /system/log", s.bootLog)
	prot.HandleFunc("PUT /system/update/bundle", s.updateUpload)
	prot.HandleFunc("GET /api/update", s.apiUpdate)
	prot.HandleFunc("POST /media/delete", s.mediaDelete)
	prot.HandleFunc("POST /media/off", s.mediaOff)
	prot.HandleFunc("GET /media/{area}/{name}", s.mediaFile)

	prot.HandleFunc("GET /api/session", s.apiSession)
	prot.HandleFunc("GET /api/overview", s.apiOverview)
	prot.HandleFunc("GET /api/screen.jpg", s.apiScreen)
	prot.HandleFunc("GET /api/audio/level", s.apiLevel)
	prot.HandleFunc("GET /api/sections", s.apiSections)
	prot.HandleFunc("GET /api/sections/{name}", s.apiSection)
	prot.HandleFunc("PUT /api/sections/{name}", s.apiSetSection)
	prot.HandleFunc("GET /api/config", s.apiConfig)
	prot.HandleFunc("PUT /api/config", s.apiImport)
	prot.HandleFunc("GET /api/sources", s.apiSources)
	prot.HandleFunc("POST /api/select", s.apiSelect)
	prot.HandleFunc("POST /api/identify", s.apiIdentify)
	mux.Handle("/", s.o.Auth.Require(prot))

	return s.checkHost(securityHeaders(limitBody(s.longUploads(mux))))
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "same-origin")
		hd.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; img-src 'self' data:; frame-ancestors 'none'; form-action 'self'")
		if !strings.HasPrefix(r.URL.Path, "/static/") && !strings.HasPrefix(r.URL.Path, "/ui-static/") {
			hd.Set("Cache-Control", "no-store")
		}
		h.ServeHTTP(w, r)
	})
}

// ---- pages and navigation ----

type navItem struct {
	Href, Label string
	Active      bool
	Svc         string // service section: show its status dot
}

// tab is one of the dashboard's top tabs; Sub are its pages, shown as a
// second row of tabs while it is open.
type tab struct {
	Href, Label string
	Active      bool
	Sub         []navItem
}

// pageSpec describes one settings page: some forms (blocks) plus an
// optional extra part (template "extra-<Extra>").
type pageSpec struct {
	Path, Nav, Title, Intro, Extra string
	Blocks                         []blockSpec
}

type blockSpec struct {
	Section, Group, Title, Intro string
}

// block is a rendered form.
type block struct {
	blockSpec
	Fields []ui.FieldView
	Status *statusView
	Error  string
	Saved  bool
	NoForm bool // the section has no fields
}

type page struct {
	Title, Intro, Path string
	Tabs               []tab
	Sub                []navItem
	// Back links a service's page to the list of services.
	Back *navItem
	// HeadStatus is a one-section page's state (a service, the
	// orchestrator), shown beside the page title.
	HeadStatus *statusView
	// Bar is the live state in the bottom status bar.
	Bar           *overviewJSON
	Device        DeviceInfo
	Session       *auth.Session
	CSRF          string
	Error, Notice string
	// Identifying highlights the Identify button for its 15 seconds.
	Identifying bool
	MinPassword int

	Extra   string
	Blocks  []*block
	Over    *overviewJSON
	Sources []sources.Source
	// NDI: each NDI source's address and state, on the NDI and Sources
	// pages; NDIOffline: some are offline (and can be forgotten).
	NDI        map[string]ndiView
	NDIOffline bool
	CanForget  bool
	// TS is the Tailscale page's connection card.
	TS *tailscaleView
	// Feature switches.
	HasScreen, HasMeter, CanIdentify, CanRestart, CanReboot, CanRefresh bool
	PasswordErrors                                                      map[string]string
	LoadErrors                                                          []InfoRow
	// Setup: offer a name and time zone.
	SetupName bool
	Zones     []string
	Media     *mediaPage
	// PresList is the Presentations page; Pres one of the room's own.
	PresList *presListView
	// Nearby is the Nearby rooms page; NearbyRoom one paired room's.
	Nearby     *nearbyView
	NearbyRoom *nearbyRoomView
	Phone      *phoneView
	Pres       *presView
	Diag       *diagView
	// SvcOn and SvcOff are the Services list, split by state.
	SvcOn, SvcOff []serviceJSON
	Update        *osupdate.Info
	BootLog       bool
	// NetPending: new network settings must be confirmed by this time.
	NetPending string
}

// Display groups, in tab order.
var displayGroups = []struct{ Group, Slug, Title, Intro string }{
	{display.GroupAirPlay, "airplay", "AirPlay", "Let people mirror an iPhone, iPad or Mac to this screen, like an Apple TV."},
	{display.GroupWeb, "web", "Web page", "A web page shown full screen."},
	{"", "presentations", "Presentations", "Pictures, videos and web pages shown in a loop."},
	{display.GroupNDI, "ndi", "NDI", "Video from NDI cameras and computers on the network."},
	{display.GroupIdle, "idle", "Idle screen", "A clock, shown when nothing else is selected."},
	{display.GroupOutput, "output", "Output", "How the picture is sent to the TV or projector."},
}

// core sections have their own place in the tabs; every other section
// is a service (add-on).
var core = map[string]bool{"auth": true, "fleet": true, "display": true, "ndi": true, "system": true, "updates": true, "remote": true}

func (s *Server) specs() []pageSpec {
	out := []pageSpec{{Path: "/display/sources", Nav: "Display", Title: "Live", Extra: "sources",
		Intro: "What the screen shows. Companion and the orchestrator can switch it too."}}
	groups := map[string]bool{}
	ungrouped := false
	if sec, ok := s.o.Store.Section("display"); ok {
		if sch, ok := sec.(config.Schema); ok {
			for _, f := range sch.Fields() {
				if f.Group == "" {
					ungrouped = true
				}
				groups[f.Group] = true
			}
		}
	}
	_, hasNDI := s.o.Store.Section("ndi")
	for _, g := range displayGroups {
		p := pageSpec{Path: "/display/" + g.Slug, Nav: "Display", Title: g.Title, Intro: g.Intro, Extra: g.Slug}
		if g.Group == display.GroupNDI && hasNDI {
			p.Blocks = append(p.Blocks, blockSpec{Section: "ndi", Title: "NDI software"})
		}
		if g.Group != "" && groups[g.Group] {
			p.Blocks = append(p.Blocks, blockSpec{Section: "display", Group: g.Group})
		}
		// Presentations has no settings of its own.
		if len(p.Blocks) > 0 || (g.Slug == "presentations" && s.o.Presentations != nil) {
			out = append(out, p)
		}
	}
	if _, ok := s.o.Store.Section("remote"); ok && s.o.Phone != nil {
		out = append(out, pageSpec{Path: phonePath, Nav: "Display", Title: "Phone remote", Extra: "phone",
			Intro:  "Control this screen from a phone on the same network: Previous, Pause, Next, play a presentation, switch source.",
			Blocks: []blockSpec{{Section: "remote", Title: "Settings"}}})
	}
	if ungrouped {
		out = append(out, pageSpec{Path: "/settings/display", Nav: "Display", Title: "Display settings",
			Blocks: []blockSpec{{Section: "display"}}})
	}
	ts, hasTS := s.o.Store.Section("tailscale")
	for _, sec := range s.o.Store.Sections() {
		if !core[sec.Name()] {
			p := pageSpec{Path: "/settings/" + sec.Name(), Nav: "Services", Title: sec.Title(),
				Intro: summary(sec), Blocks: []blockSpec{{Section: sec.Name()}}}
			if sec.Name() == "tailscale" {
				p.Extra = "tailscale"
			}
			// A service shared over Tailscale has its sharing settings on
			// its own page too (the Tailscale section's fields grouped
			// under the service's name).
			if hasTS && sec.Name() != "tailscale" && len(groupFields(ts, sec.Name())) > 0 {
				p.Blocks = append(p.Blocks, blockSpec{Section: "tailscale", Group: sec.Name(), Title: "Tailscale"})
			}
			out = append(out, p)
		}
	}
	_, hasSystem := s.o.Store.Section("system")
	gen := pageSpec{Path: "/system", Nav: "System", Title: "General", Extra: "device"}
	if hasSystem {
		gen.Blocks = []blockSpec{{Section: "system", Group: "identity", Title: "Name and time zone"}}
	}
	net := pageSpec{Path: "/system/network", Nav: "System", Title: "Network", Extra: "network"}
	if sys, ok := s.o.Store.Section("system"); ok {
		net.Intro = "After a change, open the dashboard at the device's new address within 3 minutes and keep the settings, or the old ones come back."
		if len(groupFields(sys, sysconf.GroupNetwork)) > 0 {
			net.Blocks = append(net.Blocks, blockSpec{Section: "system", Group: sysconf.GroupNetwork, Title: "Settings"})
		}
		if np, ok := sys.(interface{ Ports() []sysconf.PortInfo }); ok {
			for _, p := range np.Ports() {
				net.Blocks = append(net.Blocks, blockSpec{Section: "system", Group: sysconf.PortGroup(p.Key), Title: p.Label})
			}
		}
	}
	out = append(out, gen, net)
	if _, ok := s.o.Store.Section("updates"); ok || s.o.Updates != nil {
		upd := pageSpec{Path: "/system/updates", Nav: "System", Title: "Updates", Extra: "updates"}
		if ok {
			upd.Blocks = []blockSpec{{Section: "updates", Title: "Settings"}}
		}
		out = append(out, upd)
	}
	if s.o.Share != nil {
		out = append(out, pageSpec{Path: nearbyPath, Nav: "System", Title: "Nearby rooms", Extra: "nearby"})
	}
	if _, ok := s.o.Store.Section("fleet"); ok {
		out = append(out, pageSpec{Path: "/settings/fleet", Nav: "System", Title: "Orchestrator",
			Intro:  "Manages all your roomnode devices in one place.",
			Blocks: []blockSpec{{Section: "fleet"}}})
	}
	out = append(out,
		pageSpec{Path: "/system/password", Nav: "System", Title: "Password", Extra: "password",
			Blocks: []blockSpec{{Section: "auth", Title: "Logins"}}},
		pageSpec{Path: "/system/restart", Nav: "System", Title: "Restart", Extra: "restart"},
	)
	return out
}

// summary is a section's one-line description, if it has one.
func summary(sec config.Section) string {
	if d, ok := sec.(interface{ Summary() string }); ok {
		return d.Summary()
	}
	return ""
}

// spec finds the page for path. Any registered section has a page at
// /settings/{name}, even when it also appears elsewhere.
func (s *Server) spec(path string) (pageSpec, bool) {
	for _, p := range s.specs() {
		if p.Path == path {
			return p, true
		}
	}
	if name, ok := strings.CutPrefix(path, "/settings/"); ok {
		if sec, ok := s.o.Store.Section(name); ok {
			return pageSpec{Path: path, Title: sec.Title(), Blocks: []blockSpec{{Section: name}}}, true
		}
	}
	return pageSpec{}, false
}

// tabs returns the top tabs with the one holding path open. Pages are
// grouped by pageSpec.Nav: Display under Screen, add-ons under Services,
// System under Device.
func (s *Server) tabs(path string) []tab {
	screen := tab{Label: "Sources"}
	// Services' pages are reached from its list, not a second row of tabs
	// (newPage drops Sub for it); Sub only marks the tab open.
	services := tab{Href: "/services", Label: "Services"}
	device := tab{Href: "/system", Label: "Device"}
	for _, p := range s.specs() {
		it := navItem{Href: p.Path, Label: p.Title}
		switch p.Nav {
		case "Display":
			if screen.Href == "" {
				screen.Href = p.Path
			}
			screen.Sub = append(screen.Sub, it)
		case "Services":
			it.Svc = strings.TrimPrefix(p.Path, "/settings/")
			services.Sub = append(services.Sub, it)
		case "System":
			device.Sub = append(device.Sub, it)
		}
	}
	out := []tab{{Href: "/", Label: "Status"}, screen, services, device, {Href: "/diagnostics", Label: "Diagnostics"}}
	if path == "/settings/display" || path == "/settings/ndi" {
		path = "/display/"
	}
	if strings.HasPrefix(path, nearbyPath+"/") {
		path = nearbyPath
	}
	if strings.HasPrefix(path, presentationsPath+"/") {
		path = presentationsPath
	}
	for i := range out {
		t := &out[i]
		t.Active = t.Href == path
		for j := range t.Sub {
			if t.Sub[j].Href == path {
				t.Sub[j].Active, t.Active = true, true
			}
		}
		if path == "/display/" && t.Label == "Sources" {
			t.Active = true
		}
	}
	return out
}

func (s *Server) device() DeviceInfo {
	if s.o.Device == nil {
		return DeviceInfo{Hostname: "roomnode"}
	}
	return s.o.Device()
}

func (s *Server) newPage(r *http.Request, title string) *page {
	p := &page{Title: title, Path: r.URL.Path, Device: s.device(), MinPassword: auth.MinPasswordLen,
		HasScreen: s.o.Screen != nil, HasMeter: s.o.Level != nil, CanIdentify: s.o.Identify != nil, CanRestart: s.o.RestartDisplay != nil,
		CanReboot: s.o.Reboot != nil, CanRefresh: s.o.RefreshSources != nil}
	if sess, ok := auth.FromContext(r); ok {
		p.Session, p.CSRF = sess, sess.CSRF
		p.Tabs = s.tabs(r.URL.Path)
		for _, t := range p.Tabs {
			switch {
			case !t.Active:
			case t.Label == "Services":
				if r.URL.Path != t.Href {
					p.Back = &navItem{Href: t.Href, Label: t.Label}
				}
			case len(t.Sub) > 1:
				p.Sub = t.Sub
			}
		}
		p.Bar = s.overviewData(r.Context(), false)
		if s.o.NetworkPending != nil {
			if until, ok := s.o.NetworkPending(); ok {
				p.NetPending = until.Local().Format("3:04:05 PM")
			}
		}
	}
	if _, ok := s.o.Store.Section("system"); ok {
		p.SetupName, p.Zones = true, s.o.Zones
	}
	return p
}

// confirmNetworkSubmit keeps new network settings, so they are not undone.
func (s *Server) confirmNetworkSubmit(w http.ResponseWriter, r *http.Request) {
	if s.o.ConfirmNetwork == nil || !s.o.ConfirmNetwork() {
		http.Redirect(w, r, "/system/network", http.StatusSeeOther)
		return
	}
	s.log.Info("network settings confirmed on dashboard", "ip", auth.ClientIP(r))
	http.Redirect(w, r, "/system/network?msg=net-kept", http.StatusSeeOther)
}

func (s *Server) render(w http.ResponseWriter, status int, name string, p *page) {
	var buf bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&buf, "layout", p); err != nil {
		s.log.Error("render", "page", name, "err", err)
		http.Error(w, "page error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

func (s *Server) errorPage(w http.ResponseWriter, r *http.Request, status int, msg string) {
	s.render(w, status, "error", s.newPage(r, msg))
}

// ---- login / setup ----

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if s.o.Auth.NeedsSetup() {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	if _, ok := s.o.Auth.SessionFor(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, http.StatusOK, "login", s.newPage(r, "Log in"))
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	if !auth.SameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if s.o.Auth.NeedsSetup() {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	err := s.o.Auth.PasswordLogin(w, r, r.PostFormValue("password"))
	if err == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	p := s.newPage(r, "Log in")
	p.Error = sentence(err.Error())
	status := http.StatusUnauthorized
	if errors.Is(err, auth.ErrRateLimited) {
		status = http.StatusTooManyRequests
	}
	s.render(w, status, "login", p)
}

func (s *Server) setupPage(w http.ResponseWriter, r *http.Request) {
	if !s.o.Auth.NeedsSetup() {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.render(w, http.StatusOK, "setup", s.newPage(r, "Set up"))
}

// setupSystem saves the name and time zone chosen at setup, keeping the
// section's other settings.
func (s *Server) setupSystem(name, zone string) {
	if _, ok := s.o.Store.Section("system"); !ok {
		return
	}
	cur := map[string]any{}
	if v, err := s.o.Store.Get("system"); err == nil {
		if b, err := json.Marshal(v); err == nil {
			json.Unmarshal(b, &cur)
		}
	}
	if name != "" {
		cur["name"] = name
	}
	if zone != "" {
		cur["timezone"] = zone
	}
	raw, _ := json.Marshal(cur)
	if err := s.o.Store.Set("system", raw); err != nil {
		s.log.Warn("setup: name and time zone not saved", "err", err)
	}
}

// setupSubmit sets the first admin password. It only works while no
// password exists; afterwards it is changed on the Password page.
func (s *Server) setupSubmit(w http.ResponseWriter, r *http.Request) {
	if !auth.SameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if !s.o.Auth.NeedsSetup() {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	pw, confirm := r.PostFormValue("password"), r.PostFormValue("confirm")
	fail := func(msg string) {
		p := s.newPage(r, "Set up")
		p.Error = msg
		s.render(w, http.StatusBadRequest, "setup", p)
	}
	// The code shown on the TV proves the person is in the room, so
	// someone else on the network can't claim the device first.
	if err := s.o.Auth.CheckSetupCode(r, r.PostFormValue("code")); err != nil {
		p := s.newPage(r, "Set up")
		p.Error = sentence(err.Error())
		status := http.StatusForbidden
		if errors.Is(err, auth.ErrRateLimited) {
			status = http.StatusTooManyRequests
		}
		s.render(w, status, "setup", p)
		return
	}
	if msg := checkNewPassword(pw, confirm); msg != "" {
		fail(msg)
		return
	}
	name, zone := strings.TrimSpace(r.PostFormValue("name")), r.PostFormValue("timezone")
	if name != "" && sysconf.CleanName(name) == "" {
		fail("Use letters, numbers and dashes for the name.")
		return
	}
	if zone != "" && !sysconf.ValidZone(zone) {
		zone = ""
	}
	raw, _ := json.Marshal(map[string]string{"password": pw})
	if err := s.o.Store.Set(s.o.Auth.Name(), raw); err != nil {
		fail(sentence(err.Error()))
		return
	}
	s.log.Info("dashboard admin password set (first-run setup)", "ip", auth.ClientIP(r))
	if name != "" || zone != "" {
		s.setupSystem(name, zone)
	}
	if _, err := s.o.Auth.StartSession(w, r, auth.AdminUser); err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/display/sources?msg=setup", http.StatusSeeOther)
}

func checkNewPassword(pw, confirm string) string {
	switch {
	case pw == "":
		return "Please choose a password."
	case len(pw) < auth.MinPasswordLen:
		return fmt.Sprintf("The password is too short: use at least %d characters.", auth.MinPasswordLen)
	case pw != confirm:
		return "The two passwords do not match. Please type the same password twice."
	}
	return ""
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	s.o.Auth.Logout(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- settings pages ----

func (s *Server) oldSectionPage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	for _, p := range s.specs() {
		for _, b := range p.Blocks {
			if b.Section == name {
				http.Redirect(w, r, p.Path, http.StatusSeeOther)
				return
			}
		}
	}
	http.Redirect(w, r, "/settings/"+url.PathEscape(name), http.StatusSeeOther)
}

func (s *Server) specPage(w http.ResponseWriter, r *http.Request) {
	sp, ok := s.spec(r.URL.Path)
	if !ok {
		s.errorPage(w, r, http.StatusNotFound, "This page doesn't exist")
		return
	}
	p := s.buildPage(r, sp, nil)
	if saved := r.URL.Query().Get("saved"); saved != "" {
		p.Notice = "Saved."
		for _, b := range p.Blocks {
			b.Saved = b.Section == saved
		}
	}
	switch r.URL.Query().Get("msg") {
	case "password":
		p.Notice = "Password changed."
	case "restart":
		p.Notice = "The screen is restarting."
	case "reboot":
		p.Notice = "The device is restarting. This page will work again in about a minute."
	case "refresh":
		p.Notice = "Refreshing…"
	case "setup":
		p.Notice = "Password saved. Now choose what this screen shows."
	case "net-kept":
		p.Notice = "The new network settings are kept."
	case "updating":
		p.Notice = "Updating. The device restarts by itself when the update is installed; this page follows along."
	case "uploaded":
		p.Notice = "Uploaded."
	case "forgotten":
		p.Notice = "Forgotten."
	case "deleted":
		p.Notice = "Deleted."
	case "ndi-setup":
		p.Notice = "NDI video needs NDI's software. Accept the license below and save."
	case "identify":
		p.Identifying = true // the Identify button is highlighted instead
	}
	p.Error = errorText(r.URL.Query().Get("error"))
	s.render(w, http.StatusOK, "page", p)
}

// formState carries a rejected submission back into its block.
type formState struct {
	section, group string
	values         map[string]any
	errs           ui.FieldErrors
	msg            string
}

func (s *Server) buildPage(r *http.Request, sp pageSpec, fs *formState) *page {
	p := s.newPage(r, sp.Title)
	p.Intro, p.Extra = sp.Intro, sp.Extra
	if sp.Extra == "presentations" && s.o.Presentations != nil {
		p.PresList = s.presListView()
		p.Media = s.mediaView()
		if p.Media != nil {
			p.Media.KeepFree = strconv.FormatFloat(float64(s.o.Presentations.Reserve())/(1<<30), 'f', -1, 64)
			p.Media.CSRF = p.CSRF
			// Here the card counts everything presentations keep: pictures
			// uploaded here and media downloaded from the orchestrator.
			if st, ok := s.o.Presentations.Status().(presentation.Status); ok && st.Storage.Total > 0 {
				u, f := st.Storage.Used, st.Storage.Free
				p.Media.Line = presentation.GB(u) + " used by presentations · " + presentation.GB(f) + " free on the device."
				p.Media.Percent = int(u * 100 / max(u+f, 1))
				if u > 0 && p.Media.Percent == 0 {
					p.Media.Percent = 1
				}
			}
		}
	}
	if sp.Extra == "phone" && s.o.Phone != nil {
		p.Phone = s.phoneView()
	}
	if sp.Extra == "updates" && s.o.Updates != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		in := s.o.Updates.Info(ctx, r.URL.Query().Get("check") == "1")
		cancel()
		p.Update = &in
	}
	p.BootLog = sp.Extra == "updates" && s.o.BootLog != nil
	le := s.o.Store.LoadErrors()
	for _, bs := range sp.Blocks {
		sec, ok := s.o.Store.Section(bs.Section)
		if !ok {
			continue
		}
		b := &block{blockSpec: bs}
		vals := toMap(sec.Get())
		var errs ui.FieldErrors
		if fs != nil && fs.section == bs.Section && fs.group == bs.Group {
			vals, errs, b.Error = fs.values, fs.errs, fs.msg
		}
		fields := groupFields(sec, bs.Group)
		if bs.Section == "tailscale" {
			fields, b.Intro = s.tailscaleNotes(fields, bs.Group)
		}
		b.Fields = ui.Views("", fields, vals, errs)
		b.NoForm = len(fields) == 0
		// Add-ons, the orchestrator and NDI say whether they're running;
		// the device's own settings have nothing to say here (their state
		// is on the Diagnostics tab).
		if bs.Group == "" && !plainSettings[bs.Section] {
			b.Status = friendlyStatus(sec.Status())
			b.Status.onThisDevice(r)
		}
		// A page of one untitled section with a state (a service, the
		// orchestrator) shows that state beside its title.
		if b.Status != nil && len(sp.Blocks) == 1 && bs.Title == "" {
			p.HeadStatus = b.Status
		}
		if e := le[bs.Section]; e != nil && b.Error == "" {
			b.Error = "The saved settings for this page could not be used, so defaults are in effect: " + sentence(e.Error())
		}
		p.Blocks = append(p.Blocks, b)
	}
	switch sp.Extra {
	case "sources", "ndi":
		p.NDI, p.NDIOffline = s.ndiViews()
		p.CanForget = s.o.ForgetNDI != nil
		p.Sources = s.o.Sources.List()
		sort.SliceStable(p.Sources, func(i, j int) bool { return p.Sources[i].Name < p.Sources[j].Name })
		p.Over = s.overviewData(r.Context(), false)
	case "airplay":
		p.Over = s.overviewData(r.Context(), false)
	case "tailscale":
		p.TS = s.tailscaleState()
		if p.HeadStatus != nil {
			p.HeadStatus.ActionURL = "" // the card has the login button
		}
	}
	return p
}

// tailscaleNotes marks the Tailscale sharing settings of services that
// are off ("Companion is off."), and on a service's page says when
// Tailscale itself is off.
func (s *Server) tailscaleNotes(fields []config.Field, group string) ([]config.Field, string) {
	enabled := func(name string) (bool, string) {
		sec, ok := s.o.Store.Section(name)
		if !ok {
			return false, ""
		}
		on, _ := toMap(sec.Get())["enabled"].(bool)
		return on, sec.Title()
	}
	intro := ""
	if group != "" {
		if on, _ := enabled("tailscale"); !on {
			intro = "Tailscale is off. Sharing starts when it's on."
		}
		return fields, intro
	}
	out := make([]config.Field, len(fields))
	for i, f := range fields {
		if f.Group != "" && strings.HasPrefix(f.Key, "share_") {
			if on, title := enabled(f.Group); !on && title != "" {
				f.Help = strings.TrimSpace(title + " is off. " + f.Help)
			}
		}
		out[i] = f
	}
	return out, intro
}

// plainSettings are sections whose settings page shows no status.
var plainSettings = map[string]bool{"auth": true, "system": true, "updates": true, "display": true}

func groupFields(sec config.Section, group string) []config.Field {
	sch, ok := sec.(config.Schema)
	if !ok {
		return nil
	}
	var out []config.Field
	for _, f := range sch.Fields() {
		if f.Hidden {
			continue
		}
		if group == "" || f.Group == group {
			out = append(out, f)
		}
	}
	return out
}

func (s *Server) specSubmit(w http.ResponseWriter, r *http.Request) {
	sp, ok := s.spec(r.URL.Path)
	if !ok {
		s.errorPage(w, r, http.StatusNotFound, "This page doesn't exist")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "The form could not be read")
		return
	}
	switch sp.Extra {
	case "password":
		if r.PostForm.Get("form") == "password" {
			s.passwordSubmit(w, r, sp)
			return
		}
	case "restart":
		s.restartSubmit(w, r)
		return
	}
	name, group := r.PostForm.Get("section"), r.PostForm.Get("group")
	var bs *blockSpec
	for i := range sp.Blocks {
		if sp.Blocks[i].Section == name && sp.Blocks[i].Group == group {
			bs = &sp.Blocks[i]
		}
	}
	sec, ok := s.o.Store.Section(name)
	if bs == nil || !ok {
		s.errorPage(w, r, http.StatusBadRequest, "These settings don't belong on this page")
		return
	}
	fields := groupFields(sec, group)
	next, errs := ui.Parse("", fields, toMap(sec.Get()), r.PostForm)
	if errs != nil {
		p := s.buildPage(r, sp, &formState{name, group, next, errs, "Some settings need fixing. See the notes below."})
		s.render(w, http.StatusBadRequest, "page", p)
		return
	}
	if name == s.o.Auth.Name() {
		// The password changes only on its own form, with the current one.
		delete(next, "password")
		delete(next, "password_hash")
	}
	raw, _ := json.Marshal(next)
	if err := s.o.Store.Set(name, raw); err != nil {
		p := s.buildPage(r, sp, &formState{name, group, next, nil, "Not saved: " + sentence(strings.TrimPrefix(err.Error(), name+": "))})
		s.render(w, http.StatusBadRequest, "page", p)
		return
	}
	s.log.Info("settings changed on dashboard", "section", name, "group", group, "ip", auth.ClientIP(r))
	http.Redirect(w, r, sp.Path+"?saved="+url.QueryEscape(name), http.StatusSeeOther)
}

func (s *Server) passwordSubmit(w http.ResponseWriter, r *http.Request, sp pageSpec) {
	cur, pw, confirm := r.PostForm.Get("current"), r.PostForm.Get("password"), r.PostForm.Get("confirm")
	errs := map[string]string{}
	limited := false
	if cur == "" {
		errs["current"] = "Please type your current password."
	} else if err := s.o.Auth.CheckCurrent(r, cur); err != nil {
		errs["current"] = sentence(err.Error())
		limited = errors.Is(err, auth.ErrRateLimited)
	}
	if msg := checkNewPassword(pw, confirm); msg != "" {
		if pw != "" && len(pw) >= auth.MinPasswordLen {
			errs["confirm"] = msg
		} else {
			errs["password"] = msg
		}
	}
	if len(errs) == 0 {
		raw, _ := json.Marshal(map[string]string{"password": pw})
		if err := s.o.Store.Set(s.o.Auth.Name(), raw); err != nil {
			errs["password"] = sentence(err.Error())
		}
	}
	if len(errs) > 0 {
		p := s.buildPage(r, sp, nil)
		p.PasswordErrors = errs
		p.Error = "The password was not changed."
		status := http.StatusBadRequest
		if limited {
			status = http.StatusTooManyRequests
		}
		s.render(w, status, "page", p)
		return
	}
	// Changing the password ends every session; start a new one here.
	s.log.Info("dashboard admin password changed", "ip", auth.ClientIP(r))
	if _, err := s.o.Auth.StartSession(w, r, auth.AdminUser); err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, sp.Path+"?msg=password", http.StatusSeeOther)
}

func (s *Server) restartSubmit(w http.ResponseWriter, r *http.Request) {
	var (
		fn  func() error
		msg string
	)
	switch r.PostForm.Get("what") {
	case "display":
		fn, msg = s.o.RestartDisplay, "restart"
	case "reboot":
		fn, msg = s.o.Reboot, "reboot"
	}
	if fn == nil {
		s.errorPage(w, r, http.StatusBadRequest, "That isn't available on this device")
		return
	}
	s.log.Warn("restart requested on dashboard", "what", r.PostForm.Get("what"), "ip", auth.ClientIP(r))
	if err := fn(); err != nil {
		s.log.Warn("restart failed", "what", r.PostForm.Get("what"), "err", err)
		http.Redirect(w, r, "/system/restart?error=restart", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/system/restart?msg="+msg, http.StatusSeeOther)
}

// errorText turns an ?error= code into its message. Only known codes are
// shown, so a link can't put words of its own on the dashboard.
func errorText(code string) string {
	switch code {
	case "":
		return ""
	case "switch":
		return "Couldn't switch to that source. Check that it is set up, then try again."
	case "identify":
		return "Couldn't show the name on the screen. Check that a screen is connected."
	case "presentation":
		return "Couldn't do that: no presentation is playing."
	case "identify-off":
		return "Identify isn't available on this device."
	case "phone-off":
		return "Turn on the phone remote first."
	case "phone-show":
		return "Couldn't show the code on the screen. Check that a screen is connected."
	case "restart":
		return "That didn't work. Try again, or turn the device off and on."
	case "media-none":
		return "Choose one or more pictures to upload."
	case "media-too-much":
		return "That is too much at once. Upload fewer pictures per go (at most 256 MB)."
	case "media-type":
		return "Only JPG, PNG, WebP and GIF pictures can be uploaded."
	case "media-big":
		return "That picture is too big: pictures can be at most 40 MB."
	case "media-full":
		return "Not enough space on the device. Delete some pictures first."
	case "media-missing":
		return "That picture is already gone."
	case "media":
		return "Couldn't save that picture. Please try again."
	}
	if t, ok := presErrorText(code); ok {
		return t
	}
	return "Something went wrong. Please try again."
}

// sentence capitalizes an error message and ends it with a full stop.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "?") && !strings.HasSuffix(s, "!") {
		s += "."
	}
	return s
}

func toMap(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	m := map[string]any{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if dec.Decode(&m) != nil {
		return map[string]any{}
	}
	return m
}

// ---- overview ----

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(r, "Status")
	p.Over = s.overviewData(r.Context(), true)
	for _, sv := range p.Over.Services {
		sv.View.onThisDevice(r)
		if sv.Controls != nil {
			sv.Controls.CSRF = p.CSRF
		}
	}
	p.Sources = s.o.Sources.List()
	sort.SliceStable(p.Sources, func(i, j int) bool { return p.Sources[i].Name < p.Sources[j].Name })
	p.NDI, _ = s.ndiViews()
	switch r.URL.Query().Get("msg") {
	case "identify":
		p.Identifying = true // the Identify button is highlighted instead
	}
	p.Error = errorText(r.URL.Query().Get("error"))
	for name, e := range s.o.Store.LoadErrors() {
		p.LoadErrors = append(p.LoadErrors, InfoRow{name, sentence(e.Error())})
	}
	s.render(w, http.StatusOK, "overview", p)
}

type serviceJSON struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	// Summary says what the add-on does (not sent).
	Summary string `json:"-"`
	Href    string `json:"href"`
	Dot     string `json:"dot"`
	Text    string `json:"text"`
	// View is the full status, for the service cards (not sent).
	View *statusView `json:"-"`
	// Controls: the presentation's buttons (not sent).
	Controls *presControls `json:"-"`
}

// presControls is what the Presentation card's buttons need.
type presControls struct {
	CSRF    string
	Playing bool // a presentation is on: Previous, Pause, Next
	Paused  bool
	// Back: something differs from the schedule (an override, a moved or
	// paused loop, or a source picked by hand), so Back to schedule shows.
	Back bool
}

type overviewJSON struct {
	Hostname   string               `json:"hostname"`
	Version    string               `json:"version,omitempty"`
	Uptime     string               `json:"uptime,omitempty"`
	Load       string               `json:"load,omitempty"`
	Memory     string               `json:"memory,omitempty"`
	Selected   string               `json:"selected"`
	Showing    string               `json:"showing"`
	Reason     string               `json:"reason"`
	Connected  bool                 `json:"connected"`
	SignalText string               `json:"signal"`
	Resolution string               `json:"resolution,omitempty"`
	FrameRate  string               `json:"frame_rate,omitempty"`
	AirPlay    *display.AirPlayInfo `json:"airplay,omitempty"`
	IPs        []string             `json:"ips"`
	Interfaces []Interface          `json:"interfaces,omitempty"`
	Tailscale  *statusView          `json:"tailscale,omitempty"`
	Fleet      *statusView          `json:"fleet,omitempty"`
	NDI        *statusView          `json:"ndi,omitempty"`
	Services   []serviceJSON        `json:"services,omitempty"`
}

// overviewData gathers the live state. services also asks every add-on
// for its status (systemctl calls), run in parallel.
func (s *Server) overviewData(ctx context.Context, services bool) *overviewJSON {
	d := s.device()
	st := s.o.Sources.Status()
	o := &overviewJSON{Hostname: d.Hostname, Version: d.Version, Uptime: d.System.UptimeText, Load: d.System.Load,
		Memory: d.System.Memory, Selected: st.Current, Showing: st.Current, Connected: st.Connected,
		Resolution: st.Resolution, FrameRate: st.FrameRate, Interfaces: d.System.Interfaces, IPs: []string{}}
	for _, it := range d.System.Interfaces {
		o.IPs = append(o.IPs, it.IPs...)
	}
	if sec, ok := s.o.Store.Section("display"); ok {
		m := toMap(sec.Status())
		if v := str(m["showing"]); v != "" {
			o.Showing = v
		}
		// "selected" is the normal case; only say why when something
		// else (AirPlay, a lost signal, a code) decided the screen.
		if r := str(m["reason"]); r != "selected" {
			o.Reason = sentence(r)
		}
	}
	o.SignalText = "No signal"
	if o.Connected {
		o.SignalText = "Connected"
	}
	if s.o.AirPlay != nil {
		a := s.o.AirPlay()
		o.AirPlay = &a
	}
	if sec, ok := s.o.Store.Section("fleet"); ok {
		o.Fleet = friendlyStatus(sec.Status())
	}
	if sec, ok := s.o.Store.Section("ndi"); ok {
		o.NDI = friendlyStatus(sec.Status())
	}
	if !services {
		return o
	}
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	// The list is built before any status is read, so the goroutines below
	// write into a slice that no longer moves.
	var secs []config.Section
	for _, sec := range s.o.Store.Sections() {
		if core[sec.Name()] {
			continue
		}
		secs = append(secs, sec)
		o.Services = append(o.Services, serviceJSON{Name: sec.Name(), Title: sec.Title(), Summary: summary(sec), Href: "/settings/" + sec.Name()})
	}
	for i, sec := range secs {
		wg.Add(1)
		go func(i int, sec config.Section) {
			defer wg.Done()
			st := sec.Status()
			v := friendlyStatus(st)
			var pc *presControls
			if sec.Name() == "presentation" && s.o.Remote != nil {
				m := toMap(st)
				cur := s.o.Sources.Status().Current
				pc = &presControls{Playing: str(m["playing"]) != "", Paused: m["paused"] == true}
				pc.Back = str(m["override"]) != "" || pc.Paused || m["own_place"] == true ||
					(pc.Playing && cur != sources.Presentation.Name && cur != "Idle")
			}
			mu.Lock()
			o.Services[i].Controls = pc
			defer mu.Unlock()
			if v != nil {
				o.Services[i].Dot, o.Services[i].Text, o.Services[i].View = v.Dot, v.Text, v
				if sec.Name() == "tailscale" {
					o.Tailscale = v
				}
			}
		}(i, sec)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
	}
	mu.Lock()
	defer mu.Unlock()
	cp := *o
	cp.Services = append([]serviceJSON(nil), o.Services...)
	return &cp
}

func (s *Server) apiOverview(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.overviewData(r.Context(), r.URL.Query().Get("services") != "0"))
}

func (s *Server) apiLevel(w http.ResponseWriter, r *http.Request) {
	if s.o.Level == nil {
		http.Error(w, "no sound meter on this device", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.o.Level())
}

func (s *Server) apiScreen(w http.ResponseWriter, r *http.Request) {
	if s.o.Screen == nil {
		http.Error(w, "no screen preview on this device", http.StatusNotFound)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	b, err := s.o.Screen(ctx)
	if errors.Is(err, screen.ErrNoScreen) {
		// A picture that says so, so the preview needs no script to explain.
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, noScreenSVG)
		return
	}
	if err != nil {
		// Still a picture (not a 503 broken image) so the preview says
		// what is wrong; the error is in the log.
		s.log.Warn("screen capture failed", "err", err)
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, noPreviewSVG)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write(b)
}

const noScreenSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 960 540" width="960" height="540">` +
	`<rect width="960" height="540" fill="#1D1C18"/>` +
	`<text x="480" y="270" fill="#C9C2B3" font-family="Archivo,system-ui,sans-serif" font-size="40" text-anchor="middle" dominant-baseline="middle">No screen connected</text>` +
	`</svg>`

// needsNDI reports whether name is an NDI source that can't show yet
// because NDI's software isn't installed.
func (s *Server) needsNDI(name string) bool {
	if s.o.NDIReady == nil || s.o.NDIReady() {
		return false
	}
	for _, src := range s.o.Sources.List() {
		if src.Name == name {
			return src.Kind == sources.KindNDI
		}
	}
	return false
}

const noPreviewSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 960 540" width="960" height="540">` +
	`<rect width="960" height="540" fill="#1D1C18"/>` +
	`<text x="480" y="270" fill="#C9C2B3" font-family="Archivo,system-ui,sans-serif" font-size="36" text-anchor="middle" dominant-baseline="middle">Preview not available</text>` +
	`</svg>`

func (s *Server) selectSubmit(w http.ResponseWriter, r *http.Request) {
	back := "/"
	switch r.PostFormValue("back") {
	case "sources", "ndi":
		back = "/display/" + r.PostFormValue("back")
	}
	if s.needsNDI(r.PostFormValue("name")) {
		http.Redirect(w, r, "/display/ndi?msg=ndi-setup", http.StatusSeeOther)
		return
	}
	if err := s.o.Sources.Select(r.PostFormValue("name")); err != nil {
		s.log.Warn("switching source failed", "source", r.PostFormValue("name"), "err", err)
		http.Redirect(w, r, back+"?error=switch", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// presentationSubmit carries out a Presentation card button.
func (s *Server) presentationSubmit(w http.ResponseWriter, r *http.Request) {
	if s.o.Remote == nil {
		http.NotFound(w, r)
		return
	}
	a := r.PostFormValue("action")
	switch a {
	case "next", "previous", "pause", "resume", "schedule":
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	if err := s.o.Remote(remote.Action{Action: a, By: "dashboard"}); err != nil {
		s.log.Warn("presentation control failed", "action", a, "err", err)
		http.Redirect(w, r, "/?error=presentation", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) identifySubmit(w http.ResponseWriter, r *http.Request) {
	if s.o.Identify == nil {
		http.Redirect(w, r, "/?error=identify-off", http.StatusSeeOther)
		return
	}
	back := "/"
	if r.PostFormValue("back") == "system" {
		back = "/system"
	}
	if err := s.o.Identify(); err != nil {
		s.log.Warn("identify failed", "err", err)
		http.Redirect(w, r, back+"?error=identify", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, back+"?msg=identify", http.StatusSeeOther)
}

// NDISource is an NDI source's state, for Options.NDIInfo.
type NDISource struct {
	Addr   string
	Online bool
	Seen   time.Time
}

type ndiView struct {
	Addr    string
	Offline bool
	Seen    string // when last seen, for an offline source
}

func (s *Server) ndiViews() (map[string]ndiView, bool) {
	out := map[string]ndiView{}
	offline := false
	if s.o.NDIInfo != nil {
		for n, src := range s.o.NDIInfo() {
			v := ndiView{Addr: src.Addr, Offline: !src.Online}
			if v.Offline && !src.Seen.IsZero() {
				v.Seen = seenText(src.Seen, time.Now())
			}
			offline = offline || v.Offline
			out[n] = v
		}
		return out, offline
	}
	if s.o.NDIAddrs != nil {
		for n, a := range s.o.NDIAddrs() {
			out[n] = ndiView{Addr: a}
		}
	}
	return out, false
}

// seenText says when something was last seen: "3:04 PM" today, else
// "Jan 2" (with the year when it isn't this year's).
func seenText(t, now time.Time) string {
	t, now = t.Local(), now.Local()
	switch {
	case t.YearDay() == now.YearDay() && t.Year() == now.Year():
		return t.Format("3:04 PM")
	case t.Year() == now.Year():
		return t.Format("Jan 2")
	}
	return t.Format("Jan 2, 2006")
}

// forgetNDISubmit forgets one remembered NDI source, or ("all") every
// offline one.
func (s *Server) forgetNDISubmit(w http.ResponseWriter, r *http.Request) {
	if s.o.ForgetNDI == nil {
		http.Redirect(w, r, "/display/ndi", http.StatusSeeOther)
		return
	}
	name := r.PostFormValue("forget")
	if name == "all" {
		name = ""
	} else if name == "" {
		http.Redirect(w, r, "/display/ndi", http.StatusSeeOther)
		return
	}
	s.o.ForgetNDI(name)
	s.log.Info("NDI source forgotten", "source", map[bool]string{true: "every offline one", false: name}[name == ""], "ip", auth.ClientIP(r))
	http.Redirect(w, r, "/display/ndi?msg=forgotten", http.StatusSeeOther)
}

func (s *Server) refreshSubmit(w http.ResponseWriter, r *http.Request) {
	back := "/display/sources"
	if r.PostFormValue("back") == "ndi" {
		back = "/display/ndi"
	}
	if s.o.RefreshSources == nil {
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	s.o.RefreshSources()
	http.Redirect(w, r, back+"?msg=refresh", http.StatusSeeOther)
}

// ---- JSON API ----

type sectionJSON struct {
	Name      string         `json:"name"`
	Title     string         `json:"title"`
	Fields    []config.Field `json:"fields,omitempty"`
	Value     any            `json:"value"`
	Status    any            `json:"status,omitempty"`
	LoadError string         `json:"load_error,omitempty"`
}

func (s *Server) describe(sec config.Section, loadErrs map[string]error) sectionJSON {
	j := sectionJSON{Name: sec.Name(), Title: sec.Title(), Value: sec.Get(), Status: sec.Status()}
	if sch, ok := sec.(config.Schema); ok {
		j.Fields = sch.Fields()
	}
	if e := loadErrs[sec.Name()]; e != nil {
		j.LoadError = e.Error()
	}
	return j
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func (s *Server) apiSession(w http.ResponseWriter, r *http.Request) {
	sess, _ := auth.FromContext(r)
	writeJSON(w, http.StatusOK, map[string]any{"user": sess.User, "csrf_token": sess.CSRF, "expires": sess.Expires})
}

func (s *Server) apiSections(w http.ResponseWriter, r *http.Request) {
	le := s.o.Store.LoadErrors()
	out := []sectionJSON{}
	for _, sec := range s.o.Store.Sections() {
		out = append(out, s.describe(sec, le))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiSection(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.o.Store.Section(r.PathValue("name"))
	if !ok {
		writeErr(w, http.StatusNotFound, store.ErrUnknownSection)
		return
	}
	writeJSON(w, http.StatusOK, s.describe(sec, s.o.Store.LoadErrors()))
}

func (s *Server) apiSetSection(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	sec, ok := s.o.Store.Section(name)
	if !ok {
		writeErr(w, http.StatusNotFound, store.ErrUnknownSection)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if !json.Valid(body) {
		writeErr(w, http.StatusBadRequest, errors.New("body is not valid JSON"))
		return
	}
	body, status, err := s.passwordGuard(r, name, body)
	if err != nil {
		writeErr(w, status, err)
		return
	}
	if err := s.o.Store.Set(name, body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, s.describe(sec, nil))
}

// ErrNeedCurrent is returned when a request changes the password without
// the current one.
var ErrNeedCurrent = errors.New(`changing the password needs the current password in "current_password"`)

// passwordGuard lets a change to the auth section set a new password (or
// hash) only with the right "current_password", which is then removed.
// Other auth settings pass through.
func (s *Server) passwordGuard(r *http.Request, name string, raw json.RawMessage) (json.RawMessage, int, error) {
	if name != s.o.Auth.Name() {
		return raw, 0, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("auth settings must be a JSON object: %w", err)
	}
	var cur string
	if c, ok := m["current_password"]; ok {
		if err := json.Unmarshal(c, &cur); err != nil {
			return nil, http.StatusBadRequest, errors.New("current_password must be a string")
		}
		delete(m, "current_password")
	}
	changes := false
	for _, k := range []string{"password", "password_hash"} {
		var v string
		if b, ok := m[k]; ok && json.Unmarshal(b, &v) == nil && v != "" {
			changes = true
		}
	}
	if changes && !s.o.Auth.NeedsSetup() {
		if cur == "" {
			return nil, http.StatusForbidden, ErrNeedCurrent
		}
		if err := s.o.Auth.CheckCurrent(r, cur); err != nil {
			if errors.Is(err, auth.ErrRateLimited) {
				return nil, http.StatusTooManyRequests, err
			}
			return nil, http.StatusForbidden, err
		}
	}
	out, _ := json.Marshal(m)
	return out, 0, nil
}

func (s *Server) apiConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.o.Store.ExportPublic())
}

func (s *Server) apiImport(w http.ResponseWriter, r *http.Request) {
	var doc map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&doc); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("body must be a JSON object: %w", err))
		return
	}
	if raw, ok := doc[s.o.Auth.Name()]; ok {
		raw, status, err := s.passwordGuard(r, s.o.Auth.Name(), raw)
		if err != nil {
			writeErr(w, status, err)
			return
		}
		doc[s.o.Auth.Name()] = raw
	}
	if err := s.o.Store.Import(doc); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, s.o.Store.ExportPublic())
}

type statusJSON struct {
	Current    string `json:"current"`
	Connected  bool   `json:"connected"`
	Resolution string `json:"resolution,omitempty"`
	FrameRate  string `json:"frame_rate,omitempty"`
}

func (s *Server) apiSources(w http.ResponseWriter, r *http.Request) {
	st := s.o.Sources.Status()
	list := s.o.Sources.List()
	sort.SliceStable(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{
		"sources": list,
		"status":  statusJSON{st.Current, st.Connected, st.Resolution, st.FrameRate},
	})
}

func (s *Server) apiSelect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name       string `json:"name"`
		SourceName string `json:"sourceName"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Name == "" {
		req.Name = req.SourceName
	}
	if s.needsNDI(req.Name) {
		writeErr(w, http.StatusConflict, errors.New("NDI isn't set up on this device yet: accept NDI's license on the NDI page, then try again"))
		return
	}
	if err := s.o.Sources.Select(req.Name); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, sources.ErrUnknownSource) {
			status = http.StatusNotFound
		}
		writeErr(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "current": req.Name})
}

func (s *Server) apiIdentify(w http.ResponseWriter, r *http.Request) {
	if s.o.Identify == nil {
		writeErr(w, http.StatusNotImplemented, errors.New("identify not available"))
		return
	}
	if err := s.o.Identify(); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

// NDIName is an NDI source name split into its parts: senders are named
// "HOST (SOURCE)", e.g. "STUDIO-PC (Camera 1)".
type NDIName struct{ Host, Source string }

func ndiName(name string) NDIName {
	if i := strings.LastIndex(name, " ("); i > 0 && strings.HasSuffix(name, ")") {
		return NDIName{Host: name[:i], Source: name[i+2 : len(name)-1]}
	}
	return NDIName{Source: name}
}

func hasNDI(list []sources.Source) bool {
	for _, s := range list {
		if s.Kind == sources.KindNDI {
			return true
		}
	}
	return false
}
