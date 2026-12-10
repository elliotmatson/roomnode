package display

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/players"
	"github.com/elliotmatson/roomnode/internal/sources"
	"github.com/elliotmatson/roomnode/internal/sway"
)

var (
	_ sources.Switcher = (*Manager)(nil)
	_ config.Section   = (*Manager)(nil)
	_ config.Schema    = (*Manager)(nil)
	_ Sink             = (*sources.Manager)(nil)
)

// ---- fakes ----

type fakeComp struct {
	mu   sync.Mutex
	cmds []string
	wins []Window
	// gone: commands naming this window fail, as sway's do once it has closed.
	gone int64
}

func (f *fakeComp) Run(cmd string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, cmd)
	if f.gone != 0 && strings.Contains(cmd, fmt.Sprintf("[con_id=%d]", f.gone)) {
		return errors.New("No matching node.")
	}
	return nil
}
func (f *fakeComp) Windows() ([]Window, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Window(nil), f.wins...), nil
}
func (f *fakeComp) Outputs() ([]sway.Output, error) {
	return []sway.Output{{Name: "HDMI-A-1", Active: true, CurrentMode: sway.Mode{Width: 1920, Height: 1080, Refresh: 60000}}}, nil
}
func (f *fakeComp) Watch(ctx context.Context, changed func()) {}

func (f *fakeComp) all() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.cmds, "\n")
}
func (f *fakeComp) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.cmds) == 0 {
		return ""
	}
	return f.cmds[len(f.cmds)-1]
}
func (f *fakeComp) removeWindow(id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, w := range f.wins {
		if w.ID == id {
			f.wins = append(f.wins[:i], f.wins[i+1:]...)
			return
		}
	}
}
func (f *fakeComp) addWindow(w Window) {
	f.mu.Lock()
	f.wins = append(f.wins, w)
	f.mu.Unlock()
}

type fakePlayer struct {
	kind sources.Kind
	pid  int
	fail error

	mu        sync.Mutex
	running   bool
	connected bool
	pin       string
	loading   bool
	target    string
	starts    int
	onChange  func()
}

func (p *fakePlayer) Kind() sources.Kind { return p.kind }
func (p *fakePlayer) AppID() string      { return "" }
func (p *fakePlayer) Start(_ context.Context, target string) error {
	if p.fail != nil {
		return p.fail
	}
	p.mu.Lock()
	if p.running && p.target == target {
		p.mu.Unlock()
		return nil
	}
	p.running, p.target, p.starts = true, target, p.starts+1
	p.connected = p.kind != sources.KindAirPlay && p.kind != sources.KindNDI
	p.mu.Unlock()
	return nil
}
func (p *fakePlayer) Stop() {
	p.mu.Lock()
	p.running, p.connected = false, false
	p.mu.Unlock()
}
func (p *fakePlayer) Status() players.Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := players.Status{Running: p.running, Connected: p.running && p.connected, Target: p.target, Loading: p.running && p.loading}
	if p.running {
		st.PID = p.pid
	}
	if p.running {
		st.PIN = p.pin
	}
	if st.Connected && p.kind == sources.KindAirPlay {
		st.Resolution, st.FrameRate = "1170x2532", "30"
	}
	return st
}
func (p *fakePlayer) SetOnChange(f func()) { p.mu.Lock(); p.onChange = f; p.mu.Unlock() }
func (p *fakePlayer) setConnected(c bool) {
	p.mu.Lock()
	p.connected = c
	f := p.onChange
	p.mu.Unlock()
	f()
}
func (p *fakePlayer) isRunning() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.running }

type rig struct {
	m    *Manager
	src  *sources.Manager
	comp *fakeComp
	p    map[sources.Kind]*fakePlayer
}

func newRig(t *testing.T, settings string) *rig {
	t.Helper()
	r := &rig{comp: &fakeComp{}, p: map[sources.Kind]*fakePlayer{}}
	oldSleep := sleep
	sleep = func(time.Duration) {}
	t.Cleanup(func() { sleep = oldSleep })
	for i, k := range kinds {
		r.p[k] = &fakePlayer{kind: k, pid: 1000 + i}
	}
	r.p[sources.KindNDI].fail = nil
	r.m = New(Options{
		Compositor: r.comp,
		Players:    func(k sources.Kind, _ Settings) players.Player { return r.p[k] },
		PagesAddr:  "127.0.0.1:0",
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if settings != "" {
		if err := r.m.Set(json.RawMessage(settings)); err != nil {
			t.Fatal(err)
		}
	}
	r.src = sources.NewManager(r.m)
	r.src.SetNDISources([]string{"CAM1"})
	r.m.Attach(r.src)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := r.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return r.showing() == "Idle" })
	return r
}

func (r *rig) showing() string { return r.m.Status().(State).Showing }

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// ---- tests ----

func TestStartRunsBackgroundPlayers(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com","output":"HDMI-A-1","resolution":"1920x1080@60","rotation":90}`)
	if !r.p[sources.KindAirPlay].isRunning() || !r.p[sources.KindIdle].isRunning() {
		t.Fatal("airplay and idle should run in the background")
	}
	if r.p[sources.KindWeb].isRunning() {
		t.Fatal("web should not run until selected")
	}
	if !strings.HasPrefix(r.p[sources.KindIdle].target, "http://127.0.0.1:") || !strings.HasSuffix(r.p[sources.KindIdle].target, "/idle/") {
		t.Fatal(r.p[sources.KindIdle].target)
	}
	eventually(t, func() bool {
		all := r.comp.all()
		return strings.Contains(all, "output HDMI-A-1 transform 90 mode 1920x1080@60Hz") &&
			strings.Contains(all, "workspace rn-web output HDMI-A-1") &&
			strings.HasSuffix(r.comp.last(), "workspace rn-idle")
	})
}

func TestSelectSwitchesAndPlacesWindows(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com","switch_fade":0}`)
	if err := r.src.Select("Web"); err != nil {
		t.Fatal(err)
	}
	web := r.p[sources.KindWeb]
	if !web.isRunning() || web.target != "https://example.com" {
		t.Fatalf("web player: %+v", web.Status())
	}
	if !strings.HasSuffix(r.comp.last(), "workspace rn-web") {
		t.Fatal(r.comp.last())
	}
	// The browser window appears: it is moved to its workspace, fullscreen.
	r.comp.addWindow(Window{ID: 77, PID: web.pid})
	r.m.nudge()
	eventually(t, func() bool {
		return strings.Contains(r.comp.all(), "[con_id=77] move container to workspace rn-web; [con_id=77] fullscreen enable")
	})
	// Status reaches sources.Manager: web is "connected" at the output mode.
	eventually(t, func() bool {
		st := r.src.Status()
		return st.Current == "Web" && st.Connected && st.Resolution == "1920x1080" && st.FrameRate == "60"
	})
	// Switching away keeps the web page on screen until the slides
	// window is up and settled; then the web player stops.
	old := settleTime
	settleTime = 50 * time.Millisecond
	t.Cleanup(func() { settleTime = old })
	if err := r.src.Select("Slides"); err != nil {
		t.Fatal(err)
	}
	slides := r.p[sources.KindSlides]
	if !web.isRunning() || !slides.isRunning() || !strings.HasSuffix(r.comp.last(), "workspace rn-web") {
		t.Fatalf("web should stay up while slides starts: %s", r.comp.last())
	}
	r.comp.addWindow(Window{ID: 78, PID: slides.pid})
	r.m.nudge()
	eventually(t, func() bool { return !web.isRunning() && strings.HasSuffix(r.comp.last(), "workspace rn-slides") })
}

func TestSwitchFadesThroughBlack(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com","switch_fade":300}`)
	old := settleTime
	settleTime = time.Millisecond
	t.Cleanup(func() { settleTime = old })
	r.src.Select("Web")
	r.comp.addWindow(Window{ID: 77, PID: r.p[sources.KindWeb].pid})
	r.m.nudge()
	eventually(t, func() bool { return strings.Contains(r.comp.all(), "workspace rn-web") })
	r.src.Select("Slides")
	r.comp.addWindow(Window{ID: 78, PID: r.p[sources.KindSlides].pid})
	time.Sleep(5 * time.Millisecond)
	r.m.nudge()
	eventually(t, func() bool { return r.comp.last() == "[con_id=78] opacity 1.00" })
	all := r.comp.all()
	// 300 ms: 5 steps of 30 ms out, then 5 in.
	for _, want := range []string{
		"[con_id=77] opacity 0.80",
		"[con_id=77] opacity 0.00",
		"[con_id=78] opacity 0.00; [con_id=78] fullscreen enable; workspace rn-slides",
		"[con_id=77] opacity 1.00",
		"[con_id=78] opacity 0.40",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing %q in:\n%s", want, all)
		}
	}
	if i, j := strings.Index(all, "[con_id=77] opacity 0.00"), strings.Index(all, "fullscreen enable; workspace rn-slides"); i < 0 || i > j {
		t.Fatal("web should be faded out before the switch")
	}
}

func TestFadeStopsWhenOldWindowCloses(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com","switch_fade":1000}`)
	old := settleTime
	settleTime = time.Millisecond
	t.Cleanup(func() { settleTime = old })
	r.src.Select("Web")
	r.comp.addWindow(Window{ID: 77, PID: r.p[sources.KindWeb].pid})
	r.m.nudge()
	eventually(t, func() bool { return strings.Contains(r.comp.all(), "workspace rn-web") })
	r.comp.mu.Lock()
	r.comp.gone = 77 // sway has already closed it
	r.comp.mu.Unlock()
	r.src.Select("Slides")
	r.comp.addWindow(Window{ID: 78, PID: r.p[sources.KindSlides].pid})
	time.Sleep(5 * time.Millisecond)
	r.m.nudge()
	eventually(t, func() bool { return r.comp.last() == "[con_id=78] opacity 1.00" })
	all := r.comp.all()
	if !strings.Contains(all, "[con_id=78] opacity 0.00; [con_id=78] fullscreen enable; workspace rn-slides") {
		t.Fatalf("no switch:\n%s", all)
	}
	if n := strings.Count(all, "[con_id=77] opacity 0."); n != 1 {
		t.Fatalf("fade went on stepping a closed window (%d steps):\n%s", n, all)
	}
}

func TestSwitchWhenShownSourceGoes(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com"}`)
	idle := r.p[sources.KindIdle]
	r.comp.addWindow(Window{ID: 70, PID: idle.pid})
	r.m.nudge()
	eventually(t, func() bool { return strings.Contains(r.comp.all(), "[con_id=70] fullscreen enable") })
	old := switchTimeout
	switchTimeout = 100 * time.Millisecond
	t.Cleanup(func() { switchTimeout = old })
	// The web page never opens a window: after switchTimeout it is shown anyway.
	r.src.Select("Web")
	if r.showing() != "Idle" {
		t.Fatal(r.showing())
	}
	eventually(t, func() bool { return r.showing() == "Web" })
	// Nothing to wait for once what's on screen is gone.
	r.comp.mu.Lock()
	r.comp.wins = nil
	r.comp.mu.Unlock()
	r.src.Select("Slides")
	eventually(t, func() bool { return r.showing() == "Slides" })
}

func TestAirPlayOverridesWebAndReturns(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com"}`)
	r.src.Select("Web")
	ap := r.p[sources.KindAirPlay]
	ap.setConnected(true)
	eventually(t, func() bool { return r.showing() == "AirPlay" })
	if !strings.HasSuffix(r.comp.last(), "workspace rn-airplay") {
		t.Fatal(r.comp.last())
	}
	if !r.p[sources.KindWeb].isRunning() {
		t.Fatal("selected web player should keep running under the override")
	}
	eventually(t, func() bool {
		st := r.src.Status()
		return st.Current == "Web" && st.Connected && st.Resolution == "1170x2532"
	})
	ap.setConnected(false)
	eventually(t, func() bool { return r.showing() == "Web" })
	if r.p[sources.KindWeb].starts != 1 {
		t.Fatal("web reloaded after airplay ended")
	}
}

func TestAirPlayOverrideOffIgnoresAirPlay(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com","airplay_override":false}`)
	r.src.Select("Web")
	r.p[sources.KindAirPlay].setConnected(true)
	time.Sleep(30 * time.Millisecond)
	if r.showing() != "Web" {
		t.Fatal(r.showing())
	}
}

func TestSelectAirPlayWithoutPhoneShowsIdle(t *testing.T) {
	r := newRig(t, "")
	if err := r.src.Select("AirPlay"); err != nil {
		t.Fatal(err)
	}
	if r.showing() != "Idle" {
		t.Fatal(r.showing())
	}
	// The idle fallback is not a live signal for the AirPlay selection.
	r.p[sources.KindIdle].setConnected(true)
	if ls := r.m.currentLive(); ls.connected {
		t.Fatalf("idle fallback reported as connected: %+v", ls)
	}
	r.p[sources.KindAirPlay].setConnected(true)
	eventually(t, func() bool { return r.showing() == "AirPlay" })
	eventually(t, func() bool { return r.m.currentLive().connected })
}

func TestNDILostFallsBackAfterGrace(t *testing.T) {
	old := ndiGrace
	ndiGrace = 60 * time.Millisecond
	t.Cleanup(func() { ndiGrace = old })
	r := newRig(t, "")
	ndi := r.p[sources.KindNDI]
	if err := r.src.Select("CAM1"); err != nil {
		t.Fatal(err)
	}
	if r.showing() != "CAM1" || ndi.target != "CAM1" {
		t.Fatalf("showing %s target %s", r.showing(), ndi.target)
	}
	// Never connected: after the grace period, the recheck timer falls back.
	eventually(t, func() bool { return r.showing() == "Idle" })
	if !ndi.isRunning() {
		t.Fatal("NDI viewer must keep running so the signal can return")
	}
	ndi.setConnected(true)
	eventually(t, func() bool { return r.showing() == "CAM1" })
}

func TestShowErrorKeepsPreviousSource(t *testing.T) {
	r := newRig(t, "")
	r.p[sources.KindNDI].fail = errors.New("NDI viewer command not set")
	err := r.src.Select("CAM1")
	if err == nil || !strings.Contains(err.Error(), "NDI viewer") {
		t.Fatalf("want error, got %v", err)
	}
	if r.src.Status().Current != "Idle" || r.showing() != "Idle" {
		t.Fatalf("current=%s showing=%s", r.src.Status().Current, r.showing())
	}
}

func TestSetValidation(t *testing.T) {
	r := newRig(t, "")
	before := r.m.Get()
	for _, bad := range []string{
		`{"rotation":45}`, `{"resolution":"big"}`, `{"web_url":"example.com"}`,
		`{"slides_interval":0}`, `{"unknown_key":1}`,
		`{"airplay_access":"fixed","airplay_pin":"12a4"}`, `{"airplay_access":"password","airplay_password":"short"}`,
		`{"airplay_access":"password","airplay_password":"-rmrf123"}`, `{"airplay_access":"sometimes"}`,
	} {
		if err := r.m.Set(json.RawMessage(bad)); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
	if r.m.Get() != before {
		t.Fatal("invalid Set changed settings")
	}
	good := json.RawMessage(`{"web_url":"https://a.example","airplay_require_code":true}`)
	if err := r.m.Set(good); err != nil {
		t.Fatal(err)
	}
	starts := r.p[sources.KindIdle].starts
	if err := r.m.Set(good); err != nil || r.p[sources.KindIdle].starts != starts {
		t.Fatal("second identical Set should be a no-op")
	}
	if got := r.m.Get().(Settings); got.WebURL != "https://a.example" || got.AirPlayAccess != AccessEvery || !got.AirPlayOverride {
		t.Fatalf("%+v", got)
	}
	if len(r.m.Fields()) == 0 {
		t.Fatal("no fields")
	}
}

func TestPages(t *testing.T) {
	dir := t.TempDir()
	setMediaRoot(t, filepath.Dir(dir))
	for _, f := range []string{"b.png", "a.jpg", "c.png", "notes.txt", ".hidden.png"} {
		os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644)
	}
	os.WriteFile(filepath.Join(dir, ".off.json"), []byte(`["c.png"]`), 0o644) // turned off
	m := New(Options{Compositor: &fakeComp{}})
	if err := m.Set(json.RawMessage(`{"slides_dir":` + jsonString(dir) + `,"slides_interval":7,"idle_message":"Welcome"}`)); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()

	var list struct {
		Interval int
		Images   []string
	}
	getJSON(t, srv.URL+"/slides/list", &list)
	if list.Interval != 7 || strings.Join(list.Images, ",") != "a.jpg,b.png" {
		t.Fatalf("%+v", list)
	}
	if res, _ := http.Get(srv.URL + "/slides/img/a.jpg"); res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	for _, bad := range []string{"notes.txt", "..%2Fsecret.png", ".hidden.png"} {
		if res, _ := http.Get(srv.URL + "/slides/img/" + bad); res.StatusCode != 404 {
			t.Errorf("%s: %s", bad, res.Status)
		}
	}
	var info map[string]any
	getJSON(t, srv.URL+"/idle/info", &info)
	if info["message"] != "Welcome" || info["hostname"] == "" {
		t.Fatalf("%v", info)
	}
	for _, p := range []string{"/idle/", "/slides/"} {
		if res, _ := http.Get(srv.URL + p); res.StatusCode != 200 {
			t.Fatal(p, res.Status)
		}
	}
}

func getJSON(t *testing.T, url string, v any) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if err := json.NewDecoder(res.Body).Decode(v); err != nil {
		t.Fatal(err)
	}
}

func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

func (p *fakePlayer) setPIN(pin string) {
	p.mu.Lock()
	p.pin = pin
	f := p.onChange
	p.mu.Unlock()
	f()
}

func TestAirPlayCodeShownOnIdleScreen(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com","airplay_require_code":true}`)
	r.src.Select("Web")
	ap := r.p[sources.KindAirPlay]
	ap.setPIN("4821")
	eventually(t, func() bool { return r.showing() == "Idle" })
	if in := r.m.IdleInfo(); in.Code != "4821" {
		t.Fatalf("idle info %+v", in)
	}
	if a := r.m.AirPlay(); a.Code != "4821" || !a.RequireCode {
		t.Fatalf("airplay %+v", a)
	}
	// The phone typed it and starts mirroring: AirPlay takes the screen.
	ap.setPIN("")
	ap.setConnected(true)
	eventually(t, func() bool { return r.showing() == "AirPlay" })
	ap.setConnected(false)
	eventually(t, func() bool { return r.showing() == "Web" })
	// Nobody typed it: the code times out and the selection returns.
	ap.setPIN("1111")
	eventually(t, func() bool { return r.showing() == "Idle" })
	ap.setPIN("")
	eventually(t, func() bool { return r.showing() == "Web" })
}

func TestLegacySettingsMigrate(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		override bool
		access   string
	}{
		{`{"mode":"auto","rules":"AirPlay overrides web, slides, idle\nndi lost after 5s -> Idle","airplay_pin":""}`, true, ""},
		{`{"mode":"manual","rules":"AirPlay overrides all"}`, false, ""},
		{`{"mode":"auto","rules":"ndi lost -> Idle"}`, false, ""},
		{`{"mode":"auto","airplay_pin":"1234"}`, true, AccessFixed},
		{`{"mode":"manual","airplay_override":true}`, true, ""},
		{`{}`, true, ""},
	} {
		s, err := parseSettings(json.RawMessage(tc.raw))
		if err != nil {
			t.Fatalf("%s: %v", tc.raw, err)
		}
		if s.AirPlayOverride != tc.override || s.AirPlayAccess != tc.access {
			t.Errorf("%s: override=%v access=%q", tc.raw, s.AirPlayOverride, s.AirPlayAccess)
		}
	}
	// A whole display section from the previous version loads.
	old := `{"output":"","resolution":"","rotation":0,"mode":"auto","rules":"AirPlay overrides web, slides, idle\nndi lost after 5s -> Idle\nairplay lost -> Idle","web_url":"https://example.com","slides_dir":"/var/lib/roomnode/slides","slides_interval":5,"slides_transition":"fade","airplay_enabled":true,"airplay_name":"","airplay_pin":"","airplay_fps":30,"ndi_viewer_cmd":"","idle_logo":"","idle_message":"","chromium_path":"chromium","uxplay_path":"uxplay"}`
	if _, err := parseSettings(json.RawMessage(old)); err != nil {
		t.Fatal(err)
	}
}

func TestSetupInfo(t *testing.T) {
	m := New(Options{Compositor: &fakeComp{}})
	if in := m.IdleInfo(); in.Setup {
		t.Fatal("setup without a check")
	}
	needs := true
	m.SetSetup(func() bool { return needs }, 80)
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()
	var in IdleInfo
	getJSON(t, srv.URL+"/idle/info", &in)
	if !in.Setup || in.Hostname == "" {
		t.Fatalf("%+v", in)
	}
	if len(in.URLs) > 0 {
		res, _ := http.Get(srv.URL + "/idle/qr.svg")
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != "image/svg+xml" {
			t.Fatal(res.Status)
		}
	}
	needs = false
	if res, _ := http.Get(srv.URL + "/idle/qr.svg"); res.StatusCode != 404 {
		t.Fatal("qr served after setup")
	}
	got := DashboardURLs([]string{"fd00::5", "10.0.0.5"}, 8080)
	if strings.Join(got, " ") != "http://10.0.0.5:8080/ http://[fd00::5]:8080/" {
		t.Fatal(got)
	}
	if got := DashboardURLs([]string{"10.0.0.5"}, 80); got[0] != "http://10.0.0.5/" {
		t.Fatal(got)
	}
}

// Saving a setting restarts only the players it affects: changing the web
// page address must not cut off someone mirroring with AirPlay.
func TestSetRestartsOnlyAffectedPlayers(t *testing.T) {
	r := newRig(t, `{"web_url":"https://a.example"}`)
	ap := r.p[sources.KindAirPlay]
	ap.setConnected(true)
	eventually(t, func() bool { return r.showing() == "AirPlay" })
	apStarts, idleStarts := ap.starts, r.p[sources.KindIdle].starts

	if err := r.m.Set(json.RawMessage(`{"web_url":"https://b.example","idle_message":"Hi"}`)); err != nil {
		t.Fatal(err)
	}
	if !ap.isRunning() || ap.starts != apStarts || r.showing() != "AirPlay" {
		t.Fatalf("AirPlay restarted or replaced (starts %d→%d, showing %s)", apStarts, ap.starts, r.showing())
	}
	if r.p[sources.KindIdle].starts != idleStarts {
		t.Fatal("idle page restarted")
	}

	// The Web player picks up its new address when shown.
	if err := r.src.Select("Web"); err != nil {
		t.Fatal(err)
	}
	if r.p[sources.KindWeb].target != "https://b.example" {
		t.Fatal(r.p[sources.KindWeb].target)
	}
	if err := r.m.Set(json.RawMessage(`{"web_url":"https://c.example","idle_message":"Hi"}`)); err != nil {
		t.Fatal(err)
	}
	if r.p[sources.KindWeb].target != "https://c.example" {
		t.Fatal("web page not reloaded with its new address:", r.p[sources.KindWeb].target)
	}

	// An AirPlay setting does rebuild the AirPlay receiver.
	if err := r.m.Set(json.RawMessage(`{"web_url":"https://c.example","idle_message":"Hi","airplay_name":"Room 2"}`)); err != nil {
		t.Fatal(err)
	}
	if ap.starts == apStarts {
		t.Fatal("AirPlay not restarted after its name changed")
	}
}

// The NDI viewer's picture is a window of its gst-launch child: it is
// placed on the NDI workspace like the viewer's own would be.
func TestChildProcessWindowPlaced(t *testing.T) {
	r := newRig(t, "")
	if r.m.opt.ParentPID(1) < 0 {
		t.Fatal("default ParentPID")
	}
	ndi := r.p[sources.KindNDI]
	r.m.mu.Lock()
	r.m.opt.ParentPID = func(pid int) int {
		if pid == 4242 {
			return ndi.pid
		}
		return 1
	}
	r.m.mu.Unlock()
	if err := r.src.Select("CAM1"); err != nil {
		t.Fatal(err)
	}
	r.comp.addWindow(Window{ID: 88, PID: 4242})
	r.m.nudge()
	eventually(t, func() bool {
		return strings.Contains(r.comp.all(), "[con_id=88] move container to workspace rn-ndi; [con_id=88] fullscreen enable")
	})
}

func TestDescends(t *testing.T) {
	tree := map[int]int{30: 20, 20: 10, 10: 1}
	parent := func(pid int) int { return tree[pid] }
	if !descends(parent, 30, 10) || !descends(parent, 20, 10) || descends(parent, 10, 30) || descends(parent, 30, 99) {
		t.Fatal("descends wrong")
	}
}

func TestGstSink(t *testing.T) {
	for _, c := range []struct {
		v    string
		k    sources.Kind
		want string
	}{
		{"", sources.KindAirPlay, "glimagesink"},
		{"", sources.KindNDI, "glimagesink"},
		{"gl", sources.KindNDI, "glimagesink"},
		{"wayland", sources.KindAirPlay, "waylandsink"},
	} {
		if got := gstSink(c.v, c.k); got != c.want {
			t.Errorf("gstSink(%q, %s) = %q, want %q", c.v, c.k, got, c.want)
		}
	}
}

func TestAirPlayAccessMigration(t *testing.T) {
	for raw, want := range map[string]Settings{
		`{"airplay_require_code":true}`:                               {AirPlayAccess: AccessEvery},
		`{"airplay_require_code":false}`:                              {AirPlayAccess: AccessOpen},
		`{"airplay_pin":"4321"}`:                                      {AirPlayAccess: AccessFixed, AirPlayPIN: "4321"},
		`{"airplay_access":"first","airplay_require_code":true}`:      {AirPlayAccess: AccessFirst},
		`{"airplay_access":"password","airplay_password":"secret99"}`: {AirPlayAccess: AccessPassword, AirPlayPassword: "secret99"},
	} {
		got, err := parseSettings(json.RawMessage(raw))
		if err != nil {
			t.Errorf("%s: %v", raw, err)
			continue
		}
		if got.AirPlayAccess != want.AirPlayAccess || got.AirPlayPIN != want.AirPlayPIN || got.AirPlayPassword != want.AirPlayPassword {
			t.Errorf("%s: access %q pin %q pw %q", raw, got.AirPlayAccess, got.AirPlayPIN, got.AirPlayPassword)
		}
	}
}

func TestAirPlayPasswordHidden(t *testing.T) {
	r := newRig(t, `{"airplay_access":"password","airplay_password":"secret99"}`)
	if got := r.m.Get().(Settings).AirPlayPassword; got != maskedSecret {
		t.Fatalf("Get shows %q", got)
	}
	if err := r.m.Set(json.RawMessage(`{"airplay_access":"password","airplay_password":"********","airplay_name":"Chapel"}`)); err != nil {
		t.Fatal(err)
	}
	if got := r.m.Persist().(Settings); got.AirPlayPassword != "secret99" || got.AirPlayName != "Chapel" {
		t.Fatalf("%+v", got)
	}
}

// Switching between two sources of one player (Web, then the test
// pattern) fades the old picture out before the player restarts, and the
// new window in once it is up and settled.
func TestSameKindSwitchFades(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com","switch_fade":300}`)
	old := settleTime
	settleTime = time.Millisecond
	t.Cleanup(func() { settleTime = old })
	r.src.Select("Web")
	web := r.p[sources.KindWeb]
	r.comp.addWindow(Window{ID: 77, PID: web.pid})
	r.m.nudge()
	eventually(t, func() bool { return strings.Contains(r.comp.all(), "[con_id=77] fullscreen enable") })
	if err := r.src.Select(sources.TestPattern.Name); err != nil {
		t.Fatal(err)
	}
	all := r.comp.all()
	if !strings.Contains(all, "[con_id=77] opacity 0.00") || web.starts != 2 {
		t.Fatalf("old page should fade out before the restart (starts %d):\n%s", web.starts, all)
	}
	// The browser comes back with a new window: it is placed invisible,
	// then fades in.
	r.comp.removeWindow(77)
	r.comp.addWindow(Window{ID: 79, PID: web.pid})
	r.m.nudge()
	eventually(t, func() bool { return r.comp.last() == "[con_id=79] opacity 1.00" })
	all = r.comp.all()
	for _, want := range []string{"[con_id=79] opacity 0; [con_id=79] move container to workspace rn-web", "[con_id=79] opacity 0.40"} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing %q in:\n%s", want, all)
		}
	}
}

// A web page still loading isn't switched to: the old source stays on
// screen until the page says it has loaded.
func TestSwitchWaitsForPageLoad(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com","switch_fade":0}`)
	old := settleTime
	settleTime = time.Millisecond
	t.Cleanup(func() { settleTime = old })
	r.src.Select("Slides")
	r.comp.addWindow(Window{ID: 78, PID: r.p[sources.KindSlides].pid})
	r.m.nudge()
	eventually(t, func() bool { return strings.HasSuffix(r.comp.last(), "workspace rn-slides") })
	web := r.p[sources.KindWeb]
	web.mu.Lock()
	web.loading = true
	web.mu.Unlock()
	r.src.Select("Web")
	r.comp.addWindow(Window{ID: 77, PID: web.pid})
	time.Sleep(5 * time.Millisecond)
	r.m.nudge()
	time.Sleep(50 * time.Millisecond)
	if strings.HasSuffix(r.comp.last(), "workspace rn-web") {
		t.Fatal("switched before the page loaded")
	}
	web.mu.Lock()
	web.loading = false
	f := web.onChange
	web.mu.Unlock()
	f()
	eventually(t, func() bool { return strings.HasSuffix(r.comp.last(), "workspace rn-web") })
}

func TestOutputTransform(t *testing.T) {
	for _, c := range []struct {
		rot          int
		mirror, flip bool
		want         string
	}{
		{0, false, false, "normal"},
		{90, true, false, "flipped-90"},
		{0, false, true, "flipped-180"},
		{0, true, true, "180"},
		{90, false, true, "flipped-270"},
		{180, false, true, "flipped"},
	} {
		if got := outputTransform(c.rot, c.mirror, c.flip); got != c.want {
			t.Errorf("%d mirror=%v flip=%v: %s, want %s", c.rot, c.mirror, c.flip, got, c.want)
		}
	}
}
