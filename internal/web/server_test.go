package web

import (
	"context"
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
	"time"

	"github.com/elliotmatson/roomnode/internal/audio"
	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/display"
	"github.com/elliotmatson/roomnode/internal/screen"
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

// rawSection has no Schema: the dashboard shows its status only.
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
	reboots  int
	restarts int
	shots    int
	noScreen bool
	ndiOK    bool
	src      *sources.Manager
}

func newEnv(t *testing.T, more ...func(*env, *Options)) *env {
	t.Helper()
	e := &env{t: t, disp: &dispSection{cfg: dispCfg{URL: "http://x", Mode: "fit", Hidden: "keep"}}, sw: &fakeSwitcher{}}
	e.auth = auth.New(nil)
	e.store = store.New(filepath.Join(t.TempDir(), "config.json"), nil)
	if err := e.store.Register(e.auth, e.disp, &rawSection{v: json.RawMessage(`{"port":3493}`)}); err != nil {
		t.Fatal(err)
	}
	e.src = sources.NewManager(e.sw)
	o := Options{
		Store:    e.store,
		Auth:     e.auth,
		Sources:  e.src,
		NDIReady: func() bool { return e.ndiOK },
		Device:   func() DeviceInfo { return DeviceInfo{Hostname: "room-101", Rows: []InfoRow{{"Version", "dev"}}} },
		Identify: func() error { e.identify++; return nil },
		Screen: func(context.Context) ([]byte, error) {
			e.shots++
			if e.noScreen {
				return nil, screen.ErrNoScreen
			}
			return []byte("\xff\xd8fake-jpeg"), nil
		},
		RestartDisplay: func() error { e.restarts++; return nil },
		Reboot:         func() error { e.reboots++; return nil },
	}
	for _, f := range more {
		f(e, &o)
	}
	s, err := New(o)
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
	resp, _ := e.postForm("/setup", url.Values{"code": {e.auth.SetupCode()}, "password": {"supersecret"}, "confirm": {"supersecret"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/display/sources?msg=setup" {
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
	resp, body = e.postForm("/setup", url.Values{"code": {e.auth.SetupCode()}, "password": {"supersecret"}, "confirm": {"different1"}})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "do not match") {
		t.Fatalf("mismatch: %d", resp.StatusCode)
	}
	resp, _ = e.postForm("/setup", url.Values{"code": {e.auth.SetupCode()}, "password": {"short"}, "confirm": {"short"}})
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
	resp, _ = e.postForm("/setup", url.Values{"code": {e.auth.SetupCode()}, "password": {"hijacked1"}, "confirm": {"hijacked1"}})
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
	resp, _ = e.do("GET", "/settings/display", nil, nil)
	if resp.Header.Get("Location") != "/login" {
		t.Errorf("page without session: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, body := e.postForm("/login", url.Values{"password": {"wrong-password"}})
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "Incorrect password") {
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

func formCSRF(t *testing.T, body string) string {
	t.Helper()
	m := hiddenCSRF.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no csrf in form")
	}
	return m[1]
}

func TestSettingsForm(t *testing.T) {
	e := newEnv(t)
	e.setupAndLogin()
	// Old links still work.
	resp, _ := e.do("GET", "/sections/display", nil, nil)
	if resp.Header.Get("Location") != "/settings/display" {
		t.Fatalf("old link: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, body := e.do("GET", "/settings/display", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, `name="url"`) || !strings.Contains(body, `value="http://x"`) ||
		!strings.Contains(body, `class="rn-switch"`) || !strings.Contains(body, `<option value="fit" selected>fit</option>`) {
		t.Fatalf("form: %d %s", resp.StatusCode, body)
	}
	if strings.Contains(body, `name="json"`) {
		t.Fatal("raw JSON editor is gone")
	}
	csrf := formCSRF(t, body)
	form := func(kv ...string) url.Values {
		v := url.Values{"csrf_token": {csrf}, "section": {"display"}, "group": {""}}
		for i := 0; i < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return v
	}

	// Missing CSRF -> 403.
	resp, _ = e.postForm("/settings/display", url.Values{"section": {"display"}, "url": {"http://y"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no csrf: %d", resp.StatusCode)
	}
	// Valid submit; keys not in the form survive.
	resp, _ = e.postForm("/settings/display", form("enabled", "on", "url", "http://y", "rotate", "90", "mode", "fill"))
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/settings/display?saved=display" {
		t.Fatalf("submit: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if got := e.disp.Get().(dispCfg); got != (dispCfg{Enabled: true, URL: "http://y", Rotate: 90, Mode: "fill", Hidden: "keep"}) {
		t.Fatalf("cfg = %+v", got)
	}
	_, body = e.do("GET", "/settings/display?saved=display", nil, nil)
	if !strings.Contains(body, "Saved.") {
		t.Fatal("no saved notice")
	}
	// The section rejects a value: message shown, submitted values kept, nothing changed.
	resp, body = e.postForm("/settings/display", form("url", "http://z", "rotate", "45", "mode", "fit"))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "Not saved: Rotate must be a multiple of 90.") ||
		!strings.Contains(body, `value="http://z"`) {
		t.Fatalf("invalid: %d %s", resp.StatusCode, body)
	}
	if e.disp.Get().(dispCfg).URL != "http://y" {
		t.Fatal("state changed after rejected submit")
	}
	// Field problems are shown next to the field.
	resp, body = e.postForm("/settings/display", form("url", "", "rotate", "abc", "mode", "zoom"))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "Rotate: please enter a whole number.") ||
		!strings.Contains(body, "URL is required.") || !strings.Contains(body, "Mode: please pick one of the choices.") ||
		!strings.Contains(body, "rn-invalid") {
		t.Fatalf("field errors: %d %s", resp.StatusCode, body)
	}
	// Unchecked box -> false.
	resp, _ = e.postForm("/settings/display", form("url", "http://z", "rotate", "0", "mode", "fit"))
	if resp.StatusCode != http.StatusSeeOther || e.disp.Get().(dispCfg).Enabled {
		t.Fatalf("uncheck: %d %+v", resp.StatusCode, e.disp.Get())
	}
	// A section that isn't on this page is refused.
	resp, _ = e.postForm("/settings/display", url.Values{"csrf_token": {csrf}, "section": {"auth"}, "session_hours": {"1"}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong section: %d", resp.StatusCode)
	}
	// A section without fields shows its status, no editor.
	_, body = e.do("GET", "/settings/nut", nil, nil)
	if !strings.Contains(body, "Nothing to set") || strings.Contains(body, "<textarea") {
		t.Fatalf("raw section: %s", body)
	}
}

func TestNavigationGroups(t *testing.T) {
	e := newEnv(t)
	e.setupAndLogin()
	_, body := e.do("GET", "/", nil, nil)
	for _, want := range []string{
		`href="/" class="active" aria-current="page">Status</a>`, `href="/display/sources">Sources</a>`,
		`href="/services">Services</a>`, `href="/system">Device</a>`, `href="/diagnostics">Diagnostics</a>`,
		`href="/ui-static/roomnode.css"`, `src="/static/app.js"`, `src="/static/theme.js"`, `<body class="rn rn-tabbed">`,
		`class="rn-statusbar"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("overview missing %q", want)
		}
	}
	// Each tab's pages are a second row of tabs on its pages; Services
	// is a list instead, and each service's page links back to it.
	for page, wants := range map[string][]string{
		"/display/sources": {`href="/settings/display"`},
		"/system":          {`href="/system/password">Password</a>`, `href="/system/restart">Restart</a>`, `href="/system/network">Network</a>`},
		"/services":        {`class="rn-list-main" href="/settings/nut"`, `<b>NUT</b>`},
		"/settings/nut":    {`class="rn-back" href="/services"`},
		"/diagnostics":     {`Raw status`, `Frame rate`},
	} {
		_, b := e.do("GET", page, nil, nil)
		for _, want := range wants {
			if !strings.Contains(b, want) {
				t.Errorf("%s missing %q", page, want)
			}
		}
	}
	if _, b := e.do("GET", "/services", nil, nil); strings.Contains(b, `class="rn-subtabs"`) {
		t.Error("services should not have a second row of tabs")
	}
	if strings.Contains(body, "oidc") || strings.Contains(body, "single sign-on") {
		t.Error("SSO still offered")
	}
	for _, p := range []string{"/display/sources", "/system", "/system/password", "/system/restart", "/settings/nut"} {
		resp, body := e.do("GET", p, nil, nil)
		if resp.StatusCode != 200 || !strings.Contains(body, `class="active" aria-current="page"`) {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}
	resp, _ := e.do("GET", "/display/nope", nil, nil)
	if resp.StatusCode != 404 {
		t.Errorf("unknown page: %d", resp.StatusCode)
	}
	resp, _ = e.do("GET", "/auth/oidc/start", nil, nil)
	if resp.StatusCode == 200 || resp.StatusCode == http.StatusFound {
		t.Errorf("OIDC route still there: %d", resp.StatusCode)
	}
}

func TestPasswordChange(t *testing.T) {
	e := newEnv(t)
	e.setupAndLogin()
	_, body := e.do("GET", "/system/password", nil, nil)
	csrf := formCSRF(t, body)
	if !strings.Contains(body, `name="current"`) || !strings.Contains(body, `name="session_hours"`) {
		t.Fatal("password page incomplete")
	}
	change := func(cur, pw, confirm string) (*http.Response, string) {
		return e.postForm("/system/password", url.Values{"csrf_token": {csrf}, "form": {"password"},
			"current": {cur}, "password": {pw}, "confirm": {confirm}})
	}
	cases := []struct{ cur, pw, confirm, want string }{
		{"wrong-one", "newsecret1", "newsecret1", "The current password is not right."},
		{"", "newsecret1", "newsecret1", "Please type your current password."},
		{"supersecret", "newsecret1", "newsecret2", "The two passwords do not match."},
		{"supersecret", "short", "short", "too short"},
	}
	for _, c := range cases {
		resp, body := change(c.cur, c.pw, c.confirm)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, c.want) || !strings.Contains(body, "The password was not changed.") {
			t.Errorf("%+v: %d", c, resp.StatusCode)
		}
	}
	if !e.auth.CheckPassword("supersecret") {
		t.Fatal("password changed by a rejected attempt")
	}
	resp, _ := change("supersecret", "newsecret1", "newsecret1")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/system/password?msg=password" {
		t.Fatalf("change: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if !e.auth.CheckPassword("newsecret1") || e.auth.CheckPassword("supersecret") {
		t.Fatal("password not changed")
	}
	// Still logged in (a new session was started).
	resp, body = e.do("GET", "/system/password?msg=password", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, "Password changed.") {
		t.Fatalf("after change: %d", resp.StatusCode)
	}
	// Session length is a normal form on the same page.
	csrf = formCSRF(t, body)
	resp, _ = e.postForm("/system/password", url.Values{"csrf_token": {csrf}, "section": {"auth"}, "group": {""}, "session_hours": {"4"}})
	if resp.StatusCode != http.StatusSeeOther || !e.auth.CheckPassword("newsecret1") {
		t.Fatalf("session hours: %d", resp.StatusCode)
	}
}

func TestScreenshotNeedsLogin(t *testing.T) {
	e := newEnv(t)
	e.setupAndLogin()
	resp, body := e.do("GET", "/api/screen.jpg", nil, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/jpeg" || !strings.HasPrefix(body, "\xff\xd8") {
		t.Fatalf("screen: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	e.client.Jar, _ = cookiejar.New(nil)
	resp, _ = e.do("GET", "/api/screen.jpg", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized || e.shots != 1 {
		t.Fatalf("screen without login: %d (captures %d)", resp.StatusCode, e.shots)
	}
}

func TestScreenshotNoScreen(t *testing.T) {
	e := newEnv(t)
	e.setupAndLogin()
	e.noScreen = true
	resp, body := e.do("GET", "/api/screen.jpg", nil, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/svg+xml" || !strings.Contains(body, "No screen connected") {
		t.Fatalf("no screen: %d %s %q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
}

func TestOverview(t *testing.T) {
	e := newEnv(t)
	csrf := e.setupAndLogin()
	_, body := e.do("GET", "/", nil, nil)
	for _, want := range []string{`class="rn-preview" src="/api/screen.jpg"`, `data-source="Idle"`, `<h2>Live</h2>`, `>Services</h2>`, `>Source</h2>`} {
		if !strings.Contains(body, want) {
			t.Errorf("overview missing %q", want)
		}
	}
	resp, _ := e.postForm("/select", url.Values{"csrf_token": {csrf}, "name": {"Web"}})
	if resp.Header.Get("Location") != "/" || e.sw.shown[0] != "Web" {
		t.Fatalf("select: %d %v", resp.StatusCode, e.sw.shown)
	}
	_, body = e.do("GET", "/", nil, nil)
	if !strings.Contains(body, `class="rn-tile active" data-source="Web"`) {
		t.Fatal("overview doesn't mark the current source")
	}
	_, body = e.do("GET", "/api/overview", nil, nil)
	var o overviewJSON
	if err := json.Unmarshal([]byte(body), &o); err != nil || o.Selected != "Web" || o.Hostname != "room-101" || len(o.Services) != 1 {
		t.Fatalf("overview json: %v %s", err, body)
	}
	resp, _ = e.postForm("/identify", url.Values{"csrf_token": {csrf}})
	if resp.Header.Get("Location") != "/?msg=identify" || e.identify != 1 {
		t.Fatalf("identify: %s", resp.Header.Get("Location"))
	}
}

func TestRestart(t *testing.T) {
	e := newEnv(t)
	e.setupAndLogin()
	_, body := e.do("GET", "/system/restart", nil, nil)
	csrf := formCSRF(t, body)
	if !strings.Contains(body, "data-confirm=") {
		t.Error("reboot has no confirmation")
	}
	resp, _ := e.postForm("/system/restart", url.Values{"csrf_token": {csrf}, "what": {"display"}})
	if resp.Header.Get("Location") != "/system/restart?msg=restart" || e.restarts != 1 {
		t.Fatalf("restart: %s", resp.Header.Get("Location"))
	}
	resp, _ = e.postForm("/system/restart", url.Values{"csrf_token": {csrf}, "what": {"reboot"}})
	if resp.Header.Get("Location") != "/system/restart?msg=reboot" || e.reboots != 1 {
		t.Fatalf("reboot: %s", resp.Header.Get("Location"))
	}
	resp, _ = e.postForm("/system/restart", url.Values{"csrf_token": {csrf}, "what": {"nope"}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown: %d", resp.StatusCode)
	}
}

func TestStaticAndNewValidation(t *testing.T) {
	e := newEnv(t)
	for path, want := range map[string]string{
		"/ui-static/roomnode.css": "--accent",
		"/ui-static/form.js":      "data-rn-add",
		"/static/app.js":          "data-poll",
		"/static/app.css":         "rn-bare",
	} {
		resp, body := e.do("GET", path, nil, nil)
		if resp.StatusCode != 200 || !strings.Contains(body, want) {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
	resp, _ := e.do("GET", "/login", nil, nil)
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("CSP = %q", csp)
	}
	if _, err := New(Options{}); err == nil {
		t.Fatal("New accepted empty options")
	}
	st := store.New(filepath.Join(t.TempDir(), "c.json"), nil)
	if _, err := New(Options{Store: st, Auth: auth.New(nil), Sources: sources.NewManager(&fakeSwitcher{})}); err == nil {
		t.Fatal("New accepted unregistered auth section")
	}
}

// The real display section: grouped pages, the AirPlay override switch.
func TestDisplayGroupPages(t *testing.T) {
	dm := display.New(display.Options{StateDir: t.TempDir()})
	a := auth.New(nil)
	st := store.New(filepath.Join(t.TempDir(), "config.json"), nil)
	if err := st.Register(a, dm); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{Store: st, Auth: a, Sources: sources.NewManager(&fakeSwitcher{}), AirPlay: dm.AirPlay,
		Level: func() audio.Level { return audio.Level{} }})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, store: st, auth: a}
	e.srv = httptest.NewServer(s.Handler())
	defer e.srv.Close()
	jar, _ := cookiejar.New(nil)
	e.client = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	e.setupAndLogin()

	_, body := e.do("GET", "/display/airplay", nil, nil)
	for _, p := range []string{"/display/airplay", "/display/web", "/display/idle", "/display/output"} {
		if !strings.Contains(body, `href="`+p+`"`) {
			t.Errorf("nav lacks %s", p)
		}
	}
	if strings.Contains(body, `href="/display/ndi"`) {
		t.Error("no NDI page without NDI support")
	}
	if strings.Contains(body, `href="/settings/display"`) {
		t.Error("display has no ungrouped fields; no catch-all page expected")
	}
	_, body = e.do("GET", "/display/airplay", nil, nil)
	if !strings.Contains(body, "Allow AirPlay to override what&#39;s on screen") || strings.Contains(body, `name="web_url"`) ||
		!strings.Contains(body, `name="airplay_override" value="on" checked`) {
		t.Fatalf("airplay page: %s", body)
	}
	csrf := formCSRF(t, body)
	resp, _ := e.postForm("/display/airplay", url.Values{"csrf_token": {csrf}, "section": {"display"}, "group": {"airplay"},
		"airplay_enabled": {"on"}, "airplay_name": {"Chapel"}, "airplay_access": {"every"}, "airplay_fps": {"30"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save: %d", resp.StatusCode)
	}
	got := dm.Get().(display.Settings)
	if got.AirPlayOverride || got.AirPlayAccess != display.AccessEvery || got.AirPlayName != "Chapel" || got.SlidesTransition != "fade" || got.IdleShowInfo != true {
		t.Fatalf("settings = %+v", got)
	}
	// Rotation is a select of numbers and comes back as a number.
	_, body = e.do("GET", "/display/output", nil, nil)
	if !strings.Contains(body, "<h2>Level</h2>") || !strings.Contains(body, `data-level-bar="right"`) {
		t.Error("the Output page has no sound meter")
	}
	resp, body = e.postForm("/display/output", url.Values{"csrf_token": {formCSRF(t, body)}, "section": {"display"}, "group": {"output"},
		"rotation": {"90"}, "resolution": {""}, "mirror": {"on"}, "audio_output": {""}, "volume": {"80"}})
	if g := dm.Get().(display.Settings); resp.StatusCode != http.StatusSeeOther || g.Rotation != 90 || !g.Mirror || g.Volume != 80 {
		t.Fatalf("output: %d %s", resp.StatusCode, body)
	}
	resp, body = e.postForm("/display/output", url.Values{"csrf_token": {csrf}, "section": {"display"}, "group": {"output"},
		"rotation": {"0"}, "resolution": {"big"}})
	// Resolutions are a list of the screen's modes: anything else is refused.
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "pick one of the choices") {
		t.Fatalf("bad resolution: %d", resp.StatusCode)
	}
}

// Picking an NDI source before NDI's software is installed opens the NDI
// page to accept the license, instead of failing with a vague error.
func TestSelectNDINeedsSetup(t *testing.T) {
	e := newEnv(t)
	csrf := e.setupAndLogin()
	e.src.SetNDISources([]string{"CAM1"})
	n := len(e.sw.shown)
	resp, _ := e.postForm("/select", url.Values{"csrf_token": {csrf}, "name": {"CAM1"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/display/ndi?msg=ndi-setup" || len(e.sw.shown) != n {
		t.Fatalf("%d %s %v", resp.StatusCode, resp.Header.Get("Location"), e.sw.shown)
	}
	resp, body := e.do("POST", "/api/select", strings.NewReader(`{"name":"CAM1"}`), map[string]string{"X-CSRF-Token": csrf})
	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, "license") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	e.ndiOK = true
	resp, _ = e.postForm("/select", url.Values{"csrf_token": {csrf}, "name": {"CAM1"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" || e.sw.shown[len(e.sw.shown)-1] != "CAM1" {
		t.Fatalf("%d %s %v", resp.StatusCode, resp.Header.Get("Location"), e.sw.shown)
	}
}

// Remembered NDI sources that are offline are marked so, and can be
// forgotten one at a time or all together.
func TestNDIOfflineAndForget(t *testing.T) {
	var forgot []string
	e := newEnv(t, func(_ *env, o *Options) {
		o.NDIInfo = func() map[string]NDISource {
			return map[string]NDISource{
				"STUDIO (Cam 1)":  {Online: true, Addr: "10.0.0.5:5961"},
				"OLD-PC (Slides)": {Seen: time.Date(2025, 3, 4, 15, 0, 0, 0, time.Local)},
			}
		}
		o.ForgetNDI = func(n string) { forgot = append(forgot, n) }
	})
	if err := e.store.Register(&ndiSection{}); err != nil {
		t.Fatal(err)
	}
	csrf := e.setupAndLogin()
	e.src.SetNDISources([]string{"STUDIO (Cam 1)", "OLD-PC (Slides)"})
	_, body := e.do("GET", "/", nil, nil)
	if !strings.Contains(body, "Slides<small>OLD-PC · Offline") || strings.Contains(body, "STUDIO · Offline") {
		t.Fatalf("tiles: %s", body)
	}
	for _, v := range []string{"OLD-PC (Slides)", "all"} {
		resp, _ := e.postForm("/ndi/forget", url.Values{"csrf_token": {csrf}, "forget": {v}})
		if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/display/ndi?msg=forgotten" {
			t.Fatalf("forget %q: %d %s", v, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	if len(forgot) != 2 || forgot[0] != "OLD-PC (Slides)" || forgot[1] != "" {
		t.Fatalf("forgot %q", forgot)
	}
	resp, body := e.do("GET", "/display/ndi", nil, nil)
	if resp.StatusCode == http.StatusOK && strings.Contains(body, "Sources on the network") {
		for _, want := range []string{"Last seen</dt><dd>Mar 4, 2025", ">Offline</span>", `value="OLD-PC (Slides)" class="secondary small" data-confirm`, "Forget offline"} {
			if !strings.Contains(body, want) {
				t.Errorf("NDI page lacks %q", want)
			}
		}
	} else {
		t.Fatalf("NDI page: %d", resp.StatusCode)
	}
}

// ndiSection stands in for the NDI software section, which gives the
// dashboard its NDI page.
type ndiSection struct{ rawSection }

func (*ndiSection) Name() string  { return "ndi" }
func (*ndiSection) Title() string { return "NDI" }

// tsSection stands in for the Tailscale add-on: its sharing settings are
// grouped under the service they share.
type tsSection struct {
	rawSection
	status any
}

func (t *tsSection) Status() any { return t.status }

func (*tsSection) Name() string  { return "tailscale" }
func (*tsSection) Title() string { return "Tailscale" }
func (*tsSection) Fields() []config.Field {
	return []config.Field{
		{Key: "enabled", Label: "Connect to Tailscale", Type: "bool", Hidden: true},
		{Key: "auth_key", Label: "Auth key", Type: "password", Hidden: true},
		{Key: "share_companion", Label: "Share Companion", Type: "select", Group: "companion",
			Choices: []config.Option{{Value: "", Label: "Off"}, {Value: "tailnet", Label: "Tailnet"}}},
	}
}

type companionSection struct{ rawSection }

func (*companionSection) Name() string  { return "companion" }
func (*companionSection) Title() string { return "Companion" }
func (*companionSection) Fields() []config.Field {
	return []config.Field{{Key: "enabled", Label: "Run Companion", Type: "bool"}}
}

// A service's page has its Tailscale sharing settings, and each side says
// when the other is off.
func TestTailscaleSharingOnServicePage(t *testing.T) {
	e := newEnv(t)
	ts := &tsSection{rawSection: rawSection{v: json.RawMessage(`{"enabled":false}`)}}
	comp := &companionSection{rawSection{v: json.RawMessage(`{"enabled":false}`)}}
	for _, s := range []config.Section{ts, comp} {
		if err := e.store.Register(s); err != nil {
			t.Fatal(err)
		}
	}
	e.setupAndLogin()
	_, body := e.do("GET", "/settings/companion", nil, nil)
	if !strings.Contains(body, "<h2>Tailscale</h2>") || !strings.Contains(body, "Share Companion") ||
		!strings.Contains(body, "Tailscale is off.") || strings.Contains(body, "Connect to Tailscale") {
		t.Fatalf("companion page: %s", body)
	}
	_, body = e.do("GET", "/settings/tailscale", nil, nil)
	if !strings.Contains(body, "Companion is off.") {
		t.Fatalf("tailscale page: %s", body)
	}
	comp.v = json.RawMessage(`{"enabled":true}`)
	ts.v = json.RawMessage(`{"enabled":true}`)
	_, body = e.do("GET", "/settings/companion", nil, nil)
	if strings.Contains(body, "Tailscale is off.") {
		t.Error("says Tailscale is off while on")
	}
	_, body = e.do("GET", "/settings/tailscale", nil, nil)
	if strings.Contains(body, "Companion is off.") {
		t.Error("says Companion is off while on")
	}
}

// The Tailscale page leads with a connection card that follows the
// add-on's state; Connect and Disconnect set "enabled" (and the key).
func TestTailscaleConnectionCard(t *testing.T) {
	e := newEnv(t)
	ts := &tsSection{rawSection: rawSection{v: json.RawMessage(`{"enabled":false}`)}}
	if err := e.store.Register(ts); err != nil {
		t.Fatal(err)
	}
	csrf := e.setupAndLogin()
	_, body := e.do("GET", "/settings/tailscale", nil, nil)
	if !strings.Contains(body, `data-ts-state="off"`) || !strings.Contains(body, ">Connect</button>") || strings.Contains(body, `name="enabled"`) {
		t.Fatalf("off: %s", body)
	}
	resp, _ := e.postForm("/tailscale/connect", url.Values{"csrf_token": {csrf}, "auth_key": {"tskey-auth-xyz"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("connect: %d", resp.StatusCode)
	}
	var v map[string]any
	json.Unmarshal(ts.v, &v)
	if v["enabled"] != true || v["auth_key"] != "tskey-auth-xyz" {
		t.Fatalf("after connect: %s", ts.v)
	}
	for state, want := range map[string]string{
		`{"extra":{"backend_state":"NeedsLogin","login_url":"https://login.tailscale.com/a/abc"}}`:   `href="https://login.tailscale.com/a/abc"`,
		`{"extra":{"backend_state":"NeedsMachineAuth"}}`:                                             `data-ts-state="approval"`,
		`{"extra":{"backend_state":"Starting"}}`:                                                     "Connecting…",
		`{"extra":{"backend_state":"Running","dns_name":"room1.tail1.ts.net.","ips":["100.1.2.3"]}}`: "room1.tail1.ts.net</dd>",
	} {
		json.Unmarshal([]byte(state), &ts.status)
		_, body = e.do("GET", "/settings/tailscale", nil, nil)
		if !strings.Contains(body, want) {
			t.Errorf("%s: no %q", state, want)
		}
	}
	resp, _ = e.postForm("/tailscale/disconnect", url.Values{"csrf_token": {csrf}})
	json.Unmarshal(ts.v, &v)
	if resp.StatusCode != http.StatusSeeOther || v["enabled"] != false {
		t.Fatalf("disconnect: %d %s", resp.StatusCode, ts.v)
	}
}
