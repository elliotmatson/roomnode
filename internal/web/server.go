// Package web serves the roomnode device dashboard and its JSON API.
//
// Pages are rendered with html/template from embedded files (no JS build
// step, no JavaScript at all): login / first-run setup, an overview with
// device info, the source switcher and an Identify button, and one
// auto-generated settings form per registered config.Section.
//
// JSON API (all require a session; unsafe methods need X-CSRF-Token):
//
//	GET  /api/session              {"user", "csrf_token"}
//	GET  /api/sections             [{name,title,fields,value,status}]
//	GET  /api/sections/{name}      {name,title,fields,value,status}
//	PUT  /api/sections/{name}      body = section JSON -> Store.Set
//	GET  /api/config               whole document (no secrets)
//	PUT  /api/config               full or partial document -> Store.Import
//	GET  /api/sources              {"sources": [...], "status": {...}}
//	POST /api/select               {"name": "..."} (or "sourceName")
//	POST /api/identify
//
// TODO(orchestrator): machine-to-machine auth (device enrollment token)
// for the orchestrator; today the API accepts only dashboard sessions.
package web

import (
	"bytes"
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

	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/sources"
	"github.com/elliotmatson/roomnode/internal/store"
)

// DefaultAddr is the dashboard's default listen address.
const DefaultAddr = ":80"

const maxBody = 1 << 20

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// InfoRow is one label/value line on the overview.
type InfoRow struct{ Label, Value string }

// DeviceInfo describes the device on the overview page.
type DeviceInfo struct {
	Hostname string
	Rows     []InfoRow // e.g. Version, Model, IP addresses, Uptime
}

// Options configures a Server. Store, Auth and Sources are required; the
// Auth must also be registered in the Store (it is the "auth" section).
type Options struct {
	Store   *store.Store
	Auth    *auth.Auth
	Sources *sources.Manager
	// Device is called per page view; nil shows only "roomnode".
	Device func() DeviceInfo
	// Identify flashes/shows something so a person can find the box;
	// nil hides the button and makes /api/identify return 501.
	Identify func() error
	Log      *slog.Logger
}

// Server is the dashboard.
type Server struct {
	o       Options
	log     *slog.Logger
	pages   map[string]*template.Template
	setupMu sync.Mutex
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
	for _, p := range []string{"login", "setup", "overview", "section", "error"} {
		t, err := template.ParseFS(templateFS, "templates/layout.html", "templates/"+p+".html")
		if err != nil {
			return nil, fmt.Errorf("web: template %s: %w", p, err)
		}
		s.pages[p] = t
	}
	return s, nil
}

// Handler returns the dashboard's http.Handler.
func (s *Server) Handler() http.Handler {
	a := s.o.Auth
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("GET /setup", s.setupPage)
	mux.HandleFunc("POST /setup", s.setupSubmit)
	mux.HandleFunc("GET /auth/oidc/start", s.oidcStart)
	mux.HandleFunc("GET /auth/oidc/callback", s.oidcCallback)

	prot := http.NewServeMux()
	prot.HandleFunc("POST /logout", s.logout)
	prot.HandleFunc("GET /{$}", s.overview)
	prot.HandleFunc("GET /sections/{name}", s.sectionPage)
	prot.HandleFunc("POST /sections/{name}", s.sectionSubmit)
	prot.HandleFunc("POST /select", s.selectSubmit)
	prot.HandleFunc("POST /identify", s.identifySubmit)

	prot.HandleFunc("GET /api/session", s.apiSession)
	prot.HandleFunc("GET /api/sections", s.apiSections)
	prot.HandleFunc("GET /api/sections/{name}", s.apiSection)
	prot.HandleFunc("PUT /api/sections/{name}", s.apiSetSection)
	prot.HandleFunc("GET /api/config", s.apiConfig)
	prot.HandleFunc("PUT /api/config", s.apiImport)
	prot.HandleFunc("GET /api/sources", s.apiSources)
	prot.HandleFunc("POST /api/select", s.apiSelect)
	prot.HandleFunc("POST /api/identify", s.apiIdentify)
	mux.Handle("/", a.Require(prot))

	return securityHeaders(http.MaxBytesHandler(mux, maxBody))
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "same-origin")
		hd.Set("Content-Security-Policy", "default-src 'self'; script-src 'none'; frame-ancestors 'none'; form-action 'self'")
		hd.Set("Cache-Control", "no-store")
		h.ServeHTTP(w, r)
	})
}

// ---- page rendering ----

type sectionLink struct {
	Name, Title, LoadError string
}

type page struct {
	Title       string
	Device      DeviceInfo
	Session     *auth.Session
	CSRF        string
	Sections    []sectionLink
	Error       string
	Notice      string
	OIDC        bool
	MinPassword int

	// overview
	Status      sources.Status
	Sources     []sources.Source
	CanIdentify bool

	// section
	Section    sectionLink
	Fields     []fieldView
	RawJSON    string
	StatusJSON string
	// ActionLabel/ActionURL come from a status with a StatusAction method,
	// e.g. the Tailscale login link.
	ActionLabel, ActionURL string
}

type fieldView struct {
	config.Field
	Value   string
	Checked bool
}

func (s *Server) device() DeviceInfo {
	if s.o.Device == nil {
		return DeviceInfo{Hostname: "roomnode"}
	}
	return s.o.Device()
}

func (s *Server) newPage(r *http.Request, title string) *page {
	p := &page{Title: title, Device: s.device(), MinPassword: auth.MinPasswordLen}
	if sess, ok := auth.FromContext(r); ok {
		p.Session, p.CSRF = sess, sess.CSRF
		loadErrs := s.o.Store.LoadErrors()
		for _, sec := range s.o.Store.Sections() {
			l := sectionLink{Name: sec.Name(), Title: sec.Title()}
			if e := loadErrs[sec.Name()]; e != nil {
				l.LoadError = e.Error()
			}
			p.Sections = append(p.Sections, l)
		}
	}
	return p
}

func (s *Server) render(w http.ResponseWriter, status int, name string, p *page) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.pages[name].ExecuteTemplate(w, "layout", p); err != nil {
		s.log.Error("render", "page", name, "err", err)
	}
}

func (s *Server) errorPage(w http.ResponseWriter, r *http.Request, status int, msg string) {
	p := s.newPage(r, msg)
	s.render(w, status, "error", p)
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
	p := s.newPage(r, "Log in")
	p.OIDC = s.o.Auth.OIDCEnabled()
	p.Error = r.URL.Query().Get("error")
	s.render(w, http.StatusOK, "login", p)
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
	p.OIDC = s.o.Auth.OIDCEnabled()
	p.Error = err.Error()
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

// setupSubmit sets the first admin password. It only works while no
// password exists; afterwards the password is changed from the auth
// settings page (behind login).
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
	if pw != confirm {
		fail("passwords do not match")
		return
	}
	raw, _ := json.Marshal(map[string]string{"password": pw})
	if err := s.o.Store.Set(s.o.Auth.Name(), raw); err != nil {
		fail(err.Error())
		return
	}
	s.log.Info("dashboard admin password set (first-run setup)", "ip", auth.ClientIP(r))
	if _, err := s.o.Auth.StartSession(w, r, auth.AdminUser); err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	s.o.Auth.Logout(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) oidcStart(w http.ResponseWriter, r *http.Request) {
	if err := s.o.Auth.OIDCStart(w, r, r.URL.Query().Get("next")); err != nil {
		s.log.Warn("oidc start failed", "err", err)
		s.errorPage(w, r, http.StatusBadGateway, "Single sign-on unavailable: "+err.Error())
	}
}

func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	next, err := s.o.Auth.OIDCCallback(w, r)
	if err != nil {
		s.log.Warn("oidc login failed", "err", err, "ip", auth.ClientIP(r))
		status := http.StatusUnauthorized
		if errors.Is(err, auth.ErrOIDCDenied) {
			status = http.StatusForbidden
		}
		s.errorPage(w, r, status, "Sign-in failed: "+err.Error())
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// ---- dashboard pages ----

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(r, "Overview")
	p.Status = s.o.Sources.Status()
	p.Sources = s.o.Sources.List()
	p.CanIdentify = s.o.Identify != nil
	switch r.URL.Query().Get("msg") {
	case "identify":
		p.Notice = "Identifying…"
	}
	p.Error = r.URL.Query().Get("error")
	s.render(w, http.StatusOK, "overview", p)
}

func (s *Server) sectionPage(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.o.Store.Section(r.PathValue("name"))
	if !ok {
		s.errorPage(w, r, http.StatusNotFound, "No such settings page")
		return
	}
	p := s.sectionView(r, sec, nil)
	if r.URL.Query().Get("saved") == "1" {
		p.Notice = "Saved."
	}
	s.render(w, http.StatusOK, "section", p)
}

// sectionView builds the form; if override is non-nil its values (the
// rejected submission) are shown instead of the current settings.
func (s *Server) sectionView(r *http.Request, sec config.Section, override map[string]any) *page {
	p := s.newPage(r, sec.Title())
	p.Section = sectionLink{Name: sec.Name(), Title: sec.Title()}
	cur := override
	if cur == nil {
		cur = toMap(sec.Get())
	}
	if sch, ok := sec.(config.Schema); ok {
		for _, f := range sch.Fields() {
			fv := fieldView{Field: f}
			if v, ok := cur[f.Key]; ok && v != nil && f.Type != "password" {
				switch x := v.(type) {
				case bool:
					fv.Checked = x
				case string:
					fv.Value = x
				case json.Number:
					fv.Value = x.String()
				default:
					b, _ := json.Marshal(x)
					fv.Value = string(b)
				}
			}
			p.Fields = append(p.Fields, fv)
		}
	} else {
		b, _ := json.MarshalIndent(sec.Get(), "", "  ")
		p.RawJSON = string(b)
	}
	if st := sec.Status(); st != nil {
		b, _ := json.MarshalIndent(st, "", "  ")
		p.StatusJSON = string(b)
		if a, ok := st.(interface{ StatusAction() (string, string) }); ok {
			if label, u := a.StatusAction(); strings.HasPrefix(u, "https://") {
				p.ActionLabel, p.ActionURL = label, u
			}
		}
	}
	return p
}

func (s *Server) sectionSubmit(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.o.Store.Section(r.PathValue("name"))
	if !ok {
		s.errorPage(w, r, http.StatusNotFound, "No such settings page")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "Bad form")
		return
	}
	var raw json.RawMessage
	var submitted map[string]any
	if sch, ok := sec.(config.Schema); ok {
		vals, err := formToValues(toMap(sec.Get()), sch.Fields(), r)
		submitted = vals
		if err == nil {
			raw, err = json.Marshal(vals)
		}
		if err != nil {
			p := s.sectionView(r, sec, vals)
			p.Error = err.Error()
			s.render(w, http.StatusBadRequest, "section", p)
			return
		}
	} else {
		raw = json.RawMessage(r.PostFormValue("json"))
	}
	if err := s.o.Store.Set(sec.Name(), raw); err != nil {
		p := s.sectionView(r, sec, submitted)
		if submitted == nil {
			p.RawJSON = string(raw)
		}
		p.Error = err.Error()
		s.render(w, http.StatusBadRequest, "section", p)
		return
	}
	http.Redirect(w, r, "/sections/"+sec.Name()+"?saved=1", http.StatusSeeOther)
}

// formToValues overlays the form onto the current settings so keys the
// form doesn't cover survive. Empty password fields are omitted (meaning
// "unchanged"); unchecked checkboxes are false.
func formToValues(cur map[string]any, fields []config.Field, r *http.Request) (map[string]any, error) {
	if cur == nil {
		cur = map[string]any{}
	}
	var errs []error
	for _, f := range fields {
		v := r.PostForm.Get(f.Key)
		switch f.Type {
		case "bool":
			cur[f.Key] = v == "on" || v == "true"
		case "int":
			if v == "" {
				delete(cur, f.Key)
				continue
			}
			n, err := strconv.Atoi(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: must be a whole number", f.Label))
				cur[f.Key] = v
				continue
			}
			cur[f.Key] = n
		case "password":
			if v == "" {
				delete(cur, f.Key)
			} else {
				cur[f.Key] = v
			}
		case "select":
			if v != "" && len(f.Options) > 0 && !contains(f.Options, v) {
				errs = append(errs, fmt.Errorf("%s: invalid choice", f.Label))
			}
			cur[f.Key] = v
		default: // string, text
			cur[f.Key] = v
		}
		if f.Required && f.Type != "bool" && f.Type != "password" && v == "" {
			errs = append(errs, fmt.Errorf("%s is required", f.Label))
		}
	}
	return cur, errors.Join(errs...)
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if x == y {
			return true
		}
	}
	return false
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

func (s *Server) selectSubmit(w http.ResponseWriter, r *http.Request) {
	if err := s.o.Sources.Select(r.PostFormValue("name")); err != nil {
		http.Redirect(w, r, "/?error="+url.QueryEscape("Could not switch: "+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) identifySubmit(w http.ResponseWriter, r *http.Request) {
	if s.o.Identify == nil {
		http.Redirect(w, r, "/?error="+url.QueryEscape("Identify is not available on this device"), http.StatusSeeOther)
		return
	}
	if err := s.o.Identify(); err != nil {
		http.Redirect(w, r, "/?error="+url.QueryEscape("Identify failed: "+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/?msg=identify", http.StatusSeeOther)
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
	if err := s.o.Store.Set(name, body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, s.describe(sec, nil))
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
