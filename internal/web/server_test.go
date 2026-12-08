package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/sources"
	"github.com/elliotmatson/roomnode/internal/store"
)

// --- fakes ---

type fakeSwitcher struct{ shown []string }

func (f *fakeSwitcher) Show(s sources.Source) error { f.shown = append(f.shown, s.Name); return nil }
func (f *fakeSwitcher) Restart() error              { return nil }

type dispCfg struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url"`
	Rotate  int    `json:"rotate"`
	Mode    string `json:"mode"`
	Hidden  string `json:"hidden"` // not in the form; must survive submits
}

type dispSection struct {
	mu  sync.Mutex
	cfg dispCfg
}

func (d *dispSection) Name() string  { return "display" }
func (d *dispSection) Title() string { return "Display" }
func (d *dispSection) Status() any   { return map[string]string{"state": "ok"} }
func (d *dispSection) Get() any {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg
}
func (d *dispSection) Set(raw json.RawMessage) error {
	var c dispCfg
	if err := json.Unmarshal(raw, &c); err != nil {
		return err
	}
	if c.Rotate%90 != 0 {
		return errors.New("rotate must be a multiple of 90")
	}
	d.mu.Lock()
	d.cfg = c
	d.mu.Unlock()
	return nil
}
func (d *dispSection) Fields() []config.Field {
	return []config.Field{
		{Key: "enabled", Label: "Enabled", Type: "bool"},
		{Key: "url", Label: "URL", Type: "string", Required: true},
		{Key: "rotate", Label: "Rotate", Type: "int"},
		{Key: "mode", Label: "Mode", Type: "select", Options: []string{"fit", "fill"}},
	}
}

// rawSection has no Schema: the dashboard shows a JSON editor.
type rawSection struct{ v json.RawMessage }

func (r *rawSection) Name() string  { return "nut" }
func (r *rawSection) Title() string { return "NUT" }
func (r *rawSection) Status() any   { return nil }
func (r *rawSection) Get() any      { return r.v }
func (r *rawSection) Set(raw json.RawMessage) error {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	r.v = append(json.RawMessage(nil), raw...)
	return nil
}

type env struct {
	t        *testing.T
	srv      *httptest.Server
	client   *http.Client
	store    *store.Store
	auth     *auth.Auth
	disp     *dispSection
	sw       *fakeSwitcher
	identify int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, disp: &dispSection{cfg: dispCfg{URL: "http://x", Mode: "fit", Hidden: "keep"}}, sw: &fakeSwitcher{}}
	e.auth = auth.New(nil)
	e.store = store.New(filepath.Join(t.TempDir(), "config.json"), nil)
	if err := e.store.Register(e.auth, e.disp, &rawSection{v: json.RawMessage(`{"port":3493}`)}); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{
		Store:    e.store,
		Auth:     e.auth,
		Sources:  sources.NewManager(e.sw),
		Device:   func() DeviceInfo { return DeviceInfo{Hostname: "room-101", Rows: []InfoRow{{"Version", "dev"}}} },
		Identify: func() error { e.identify++; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	e.srv = httptest.NewServer(s.Handler())
	t.Cleanup(e.srv.Close)
	jar, _ := cookiejar.New(nil)
	e.client = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return e
}

func (e *env) do(method, path string, body io.Reader, hdr map[string]string) (*http.Response, string) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, body)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func (e *env) postForm(path string, v url.Values) (*http.Response, string) {
	return e.do("POST", path, strings.NewReader(v.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
}

func (e *env) setupAndLogin() string {
	e.t.Helper()
	resp, _ := e.postForm("/setup", url.Values{"password": {"supersecret"}, "confirm": {"supersecret"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		e.t.Fatalf("setup: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	_, body := e.do("GET", "/api/session", nil, nil)
	var s struct {
		CSRF string `json:"csrf_token"`
	}
	json.Unmarshal([]byte(body), &s)
	if s.CSRF == "" {
		e.t.Fatalf("no csrf: %s", body)
	}
	return s.CSRF
}

var hiddenCSRF = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)

// --- tests ---

func TestFirstRunSetupFlow(t *testing.T) {
	e := newEnv(t)
	resp, _ := e.do("GET", "/", nil, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/setup" {
		t.Fatalf("got %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, _ = e.do("GET", "/login", nil, nil)
	if resp.Header.Get("Location") != "/setup" {
		t.Fatal("login should redirect to setup before a password exists")
	}
	resp, body := e.do("GET", "/setup", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, "Choose an admin password") {
		t.Fatalf("setup page: %d", resp.StatusCode)
	}
	resp, body = e.postForm("/setup", url.Values{"password": {"supersecret"}, "confirm": {"different1"}})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "do not match") {
		t.Fatalf("mismatch: %d", resp.StatusCode)
	}
	resp, _ = e.postForm("/setup", url.Values{"password": {"short"}, "confirm": {"short"}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("short password: %d", resp.StatusCode)
	}
	// Cross-origin setup is refused.
	resp, _ = e.do("POST", "/setup", strings.NewReader("password=supersecret&confirm=supersecret"),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "http://evil.example"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin setup: %d", resp.StatusCode)
	}
	e.setupAndLogin()
	// Password persisted (hash on disk, not in public export).
	if !strings.Contains(string(e.store.Export()["auth"]), "pbkdf2-sha256") {
		t.Fatal("hash not persisted")
	}
	if strings.Contains(string(e.store.ExportPublic()["auth"]), "pbkdf2") {
		t.Fatal("hash leaked")
	}
	// Setup can't be repeated.
	resp, _ = e.postForm("/setup", url.Values{"password": {"hijacked1"}, "confirm": {"hijacked1"}})
	if resp.Header.Get("Location") != "/login" || !e.auth.CheckPassword("supersecret") {
		t.Fatal("setup ran twice")
	}
}

func TestLoginLogoutAndAuthRequired(t *testing.T) {
	e := newEnv(t)
	csrf := e.setupAndLogin()
	// Log out (requires CSRF).
	resp, _ := e.postForm("/logout", url.Values{})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("logout without csrf: %d", resp.StatusCode)
	}
	resp, _ = e.postForm("/logout", url.Values{"csrf_token": {csrf}})
	if resp.Header.Get("Location") != "/login" {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	for _, p := range []string{"/api/sections", "/api/sources", "/api/config", "/api/sections/display"} {
		resp, _ = e.do("GET", p, nil, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without session: %d", p, resp.StatusCode)
		}
	}
	resp, _ = e.do("GET", "/sections/display", nil, nil)
	if resp.Header.Get("Location") != "/login" {
		t.Errorf("page without session: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, body := e.postForm("/login", url.Values{"password": {"wrong-password"}})
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "incorrect password") {
		t.Fatalf("bad login: %d", resp.StatusCode)
	}
	resp, _ = e.postForm("/login", url.Values{"password": {"supersecret"}})
	if resp.Header.Get("Location") != "/" {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	resp, body = e.do("GET", "/", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, "room-101") || !strings.Contains(body, "AirPlay") {
		t.Fatalf("overview: %d", resp.StatusCode)
	}
	if resp.Header.Get("Content-Security-Policy") == "" {
		t.Error("missing CSP")
	}
}

func TestLoginRateLimited(t *testing.T) {
	e := newEnv(t)
	e.setupAndLogin()
	e.client.Jar, _ = cookiejar.New(nil)
	var resp *http.Response
	for i := 0; i < 6; i++ {
		resp, _ = e.postForm("/login", url.Values{"password": {"nope-nope"}})
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("got %d, want 429", resp.StatusCode)
	}
}

func TestSchemaFormSubmit(t *testing.T) {
	e := newEnv(t)
	e.setupAndLogin()
	resp, body := e.do("GET", "/sections/display", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, `name="url"`) || !strings.Contains(body, `value="http://x"`) {
		t.Fatalf("form: %d %s", resp.StatusCode, body)
	}
	m := hiddenCSRF.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no csrf in form")
	}
	csrf := m[1]

	// Missing CSRF -> 403.
	resp, _ = e.postForm("/sections/display", url.Values{"url": {"http://y"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no csrf: %d", resp.StatusCode)
	}
	// Valid submit.
	resp, _ = e.postForm("/sections/display", url.Values{"csrf_token": {csrf}, "enabled": {"on"}, "url": {"http://y"}, "rotate": {"90"}, "mode": {"fill"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("submit: %d", resp.StatusCode)
	}
	got := e.disp.Get().(dispCfg)
	if got != (dispCfg{Enabled: true, URL: "http://y", Rotate: 90, Mode: "fill", Hidden: "keep"}) {
		t.Fatalf("cfg = %+v", got)
	}
	// Unchecked box -> false; invalid value rejected, state unchanged.
	resp, body = e.postForm("/sections/display", url.Values{"csrf_token": {csrf}, "url": {"http://z"}, "rotate": {"45"}, "mode": {"fit"}})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "multiple of 90") {
		t.Fatalf("invalid: %d", resp.StatusCode)
	}
	if e.disp.Get().(dispCfg).URL != "http://y" {
		t.Fatal("state changed after rejected submit")
	}
	resp, body = e.postForm("/sections/display", url.Values{"csrf_token": {csrf}, "url": {"http://z"}, "rotate": {"abc"}})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "whole number") {
		t.Fatalf("non-int: %d", resp.StatusCode)
	}
	resp, _ = e.postForm("/sections/display", url.Values{"csrf_token": {csrf}, "url": {"http://z"}, "rotate": {"0"}, "mode": {"fit"}})
	if resp.StatusCode != http.StatusSeeOther || e.disp.Get().(dispCfg).Enabled {
		t.Fatalf("uncheck: %d %+v", resp.StatusCode, e.disp.Get())
	}
}

func TestRawJSONSectionAndAuthPage(t *testing.T) {
	e := newEnv(t)
	csrf := e.setupAndLogin()
	_, body := e.do("GET", "/sections/nut", nil, nil)
	if !strings.Contains(body, `name="json"`) || !strings.Contains(body, "3493") {
		t.Fatalf("raw editor missing: %s", body)
	}
	resp, _ := e.postForm("/sections/nut", url.Values{"csrf_token": {csrf}, "json": {`{"port":1}`}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("raw submit: %d", resp.StatusCode)
	}
	resp, _ = e.postForm("/sections/nut", url.Values{"csrf_token": {csrf}, "json": {`nope`}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad raw submit: %d", resp.StatusCode)
	}
	// Auth page renders and never shows the hash; saving without a new
	// password keeps the old one.
	_, body = e.do("GET", "/sections/auth", nil, nil)
	if strings.Contains(body, "pbkdf2") || !strings.Contains(body, `type="password"`) {
		t.Fatal("auth page leaked hash or lacks password field")
	}
	resp, _ = e.postForm("/sections/auth", url.Values{"csrf_token": {csrf}, "session_hours": {"4"}, "password": {""}})
	if resp.StatusCode != http.StatusSeeOther || !e.auth.CheckPassword("supersecret") {
		t.Fatalf("auth save: %d", resp.StatusCode)
	}
}

func TestAPI(t *testing.T) {
	e := newEnv(t)
	csrf := e.setupAndLogin()
	h := map[string]string{"X-CSRF-Token": csrf, "Content-Type": "application/json"}

	_, body := e.do("GET", "/api/sections", nil, nil)
	var secs []sectionJSON
	if err := json.Unmarshal([]byte(body), &secs); err != nil || len(secs) != 3 {
		t.Fatalf("sections: %v %s", err, body)
	}
	if strings.Contains(body, "pbkdf2") {
		t.Fatal("hash leaked via API")
	}

	resp, _ := e.do("PUT", "/api/sections/display", strings.NewReader(`{"url":"http://api","rotate":180}`), nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("PUT without csrf: %d", resp.StatusCode)
	}
	resp, _ = e.do("PUT", "/api/sections/display", strings.NewReader(`{"url":"http://api","rotate":180}`), h)
	if resp.StatusCode != 200 || e.disp.Get().(dispCfg).Rotate != 180 {
		t.Fatalf("PUT: %d", resp.StatusCode)
	}
	resp, _ = e.do("PUT", "/api/sections/display", strings.NewReader(`{"rotate":7}`), h)
	if resp.StatusCode != 400 || e.disp.Get().(dispCfg).Rotate != 180 {
		t.Fatalf("bad PUT: %d", resp.StatusCode)
	}
	resp, _ = e.do("GET", "/api/sections/missing", nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("missing: %d", resp.StatusCode)
	}

	// Sources + select.
	_, body = e.do("GET", "/api/sources", nil, nil)
	if !strings.Contains(body, `"current":"Idle"`) || !strings.Contains(body, "AirPlay") {
		t.Fatalf("sources: %s", body)
	}
	resp, _ = e.do("POST", "/api/select", strings.NewReader(`{"name":"AirPlay"}`), h)
	if resp.StatusCode != 200 || len(e.sw.shown) != 1 || e.sw.shown[0] != "AirPlay" {
		t.Fatalf("select: %d %v", resp.StatusCode, e.sw.shown)
	}
	resp, _ = e.do("POST", "/api/select", strings.NewReader(`{"name":"Nope"}`), h)
	if resp.StatusCode != 404 {
		t.Fatalf("unknown source: %d", resp.StatusCode)
	}

	// Import partial doc, with unknown key preserved.
	resp, body = e.do("PUT", "/api/config", strings.NewReader(`{"display":{"url":"http://imp","rotate":0},"future":{"a":1}}`), h)
	if resp.StatusCode != 200 || e.disp.Get().(dispCfg).URL != "http://imp" || !strings.Contains(body, "future") {
		t.Fatalf("import: %d %s", resp.StatusCode, body)
	}

	// Identify.
	resp, _ = e.do("POST", "/api/identify", nil, h)
	if resp.StatusCode != 200 || e.identify != 1 {
		t.Fatalf("identify: %d", resp.StatusCode)
	}
}

func TestDashboardSourceSwitchAndIdentify(t *testing.T) {
	e := newEnv(t)
	csrf := e.setupAndLogin()
	resp, _ := e.postForm("/select", url.Values{"csrf_token": {csrf}, "name": {"Web"}})
	if resp.Header.Get("Location") != "/" || e.sw.shown[0] != "Web" {
		t.Fatalf("select: %d %v", resp.StatusCode, e.sw.shown)
	}
	resp, _ = e.postForm("/identify", url.Values{"csrf_token": {csrf}})
	if resp.Header.Get("Location") != "/?msg=identify" || e.identify != 1 {
		t.Fatalf("identify: %s", resp.Header.Get("Location"))
	}
	_, body := e.do("GET", "/", nil, nil)
	if !strings.Contains(body, "<strong>Web</strong>") {
		t.Fatal("overview doesn't show current source")
	}
}

func TestStaticAndNewValidation(t *testing.T) {
	e := newEnv(t)
	resp, body := e.do("GET", "/static/style.css", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, "--accent") {
		t.Fatalf("static: %d", resp.StatusCode)
	}
	if _, err := New(Options{}); err == nil {
		t.Fatal("New accepted empty options")
	}
	st := store.New(filepath.Join(t.TempDir(), "c.json"), nil)
	if _, err := New(Options{Store: st, Auth: auth.New(nil), Sources: sources.NewManager(&fakeSwitcher{})}); err == nil {
		t.Fatal("New accepted unregistered auth section")
	}
}
