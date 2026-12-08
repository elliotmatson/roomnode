package display

import (
	"context"
	"encoding/json"
	"errors"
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
}

func (f *fakeComp) Run(cmd string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, cmd)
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
	st := players.Status{Running: p.running, Connected: p.running && p.connected, Target: p.target}
	if p.running {
		st.PID = p.pid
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
	r := newRig(t, `{"web_url":"https://example.com"}`)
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
	// Switching away stops the web player.
	if err := r.src.Select("Slides"); err != nil {
		t.Fatal(err)
	}
	if web.isRunning() || !r.p[sources.KindSlides].isRunning() {
		t.Fatal("web should stop, slides should run")
	}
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

func TestManualModeIgnoresAirPlay(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com","mode":"manual"}`)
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
	r := newRig(t, `{"rules":"ndi lost after 60ms -> Idle"}`)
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
		`{"rotation":45}`, `{"mode":"sometimes"}`, `{"resolution":"big"}`,
		`{"airplay_pin":"12"}`, `{"rules":"ndi vanishes -> Idle"}`, `{"web_url":"example.com"}`,
		`{"slides_interval":0}`, `{"unknown_key":1}`,
	} {
		if err := r.m.Set(json.RawMessage(bad)); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
	if r.m.Get() != before {
		t.Fatal("invalid Set changed settings")
	}
	good := json.RawMessage(`{"web_url":"https://a.example","airplay_pin":"1234"}`)
	if err := r.m.Set(good); err != nil {
		t.Fatal(err)
	}
	starts := r.p[sources.KindIdle].starts
	if err := r.m.Set(good); err != nil || r.p[sources.KindIdle].starts != starts {
		t.Fatal("second identical Set should be a no-op")
	}
	if got := r.m.Get().(Settings); got.WebURL != "https://a.example" || got.Rules != DefaultRules {
		t.Fatalf("%+v", got)
	}
	if len(r.m.Fields()) == 0 {
		t.Fatal("no fields")
	}
}

func TestPages(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"b.png", "a.jpg", "notes.txt", ".hidden.png"} {
		os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644)
	}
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
