package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// fakeOrch is a scriptable orchestrator.
type fakeOrch struct {
	t  *testing.T
	ts *httptest.Server

	mu         sync.Mutex
	events     []string // "METHOD path" in order, plus anything tests append
	unauth     string   // "" accept; "json" orchestrator 401; "html" proxy 401
	hb         fleetapi.HeartbeatResponse
	config     fleetapi.DesiredConfig
	applied    []fleetapi.ConfigApplied
	results    []fleetapi.UpdateResult
	cmdResults map[int64]fleetapi.CommandResult
	commands   []fleetapi.Command
	heartbeats []fleetapi.Heartbeat
}

func newFakeOrch(t *testing.T) *fakeOrch {
	o := &fakeOrch{t: t, cmdResults: map[int64]fleetapi.CommandResult{}}
	o.ts = httptest.NewServer(http.HandlerFunc(o.serve))
	t.Cleanup(o.ts.Close)
	return o
}

func (o *fakeOrch) event(e string) {
	o.mu.Lock()
	o.events = append(o.events, e)
	o.mu.Unlock()
}

func (o *fakeOrch) count(e string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, x := range o.events {
		if x == e {
			n++
		}
	}
	return n
}

func (o *fakeOrch) serve(w http.ResponseWriter, r *http.Request) {
	o.event(r.Method + " " + r.URL.Path)
	o.mu.Lock()
	defer o.mu.Unlock()
	if r.URL.Path != "/api/v1/enroll" {
		switch o.unauth {
		case "json":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			io.WriteString(w, `{"error":"invalid device credential"}`)
			return
		case "html":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(401)
			io.WriteString(w, `<h1>Sign in to the proxy</h1>`)
			return
		}
	}
	dec := func(v any) {
		if err := json.NewDecoder(r.Body).Decode(v); err != nil {
			o.t.Errorf("%s: %v", r.URL.Path, err)
		}
	}
	switch {
	case r.URL.Path == "/api/v1/enroll":
		json.NewEncoder(w).Encode(fleetapi.EnrollResponse{DeviceID: "dev1", APIKey: "key1"})
	case r.URL.Path == "/api/v1/device/heartbeat":
		var hb fleetapi.Heartbeat
		dec(&hb)
		o.heartbeats = append(o.heartbeats, hb)
		json.NewEncoder(w).Encode(o.hb)
	case r.URL.Path == "/api/v1/device/config":
		json.NewEncoder(w).Encode(o.config)
	case r.URL.Path == "/api/v1/device/config/applied":
		var a fleetapi.ConfigApplied
		dec(&a)
		o.applied = append(o.applied, a)
		w.WriteHeader(204)
	case r.URL.Path == "/api/v1/device/update/result":
		var res fleetapi.UpdateResult
		dec(&res)
		o.results = append(o.results, res)
		w.WriteHeader(204)
	case r.URL.Path == "/api/v1/device/commands":
		json.NewEncoder(w).Encode(fleetapi.CommandPoll{Commands: o.commands})
		o.commands = nil
	case strings.HasPrefix(r.URL.Path, "/api/v1/device/commands/"):
		var id int64
		fmt.Sscanf(r.URL.Path, "/api/v1/device/commands/%d/result", &id)
		var res fleetapi.CommandResult
		dec(&res)
		o.cmdResults[id] = res
		o.events = append(o.events, fmt.Sprintf("result %d", id))
		w.WriteHeader(204)
	case r.URL.Path == "/content/slow.mp4":
		// Longer than a stall in total, but data keeps arriving.
		for i := 0; i < 6; i++ {
			io.WriteString(w, "x")
			w.(http.Flusher).Flush()
			o.mu.Unlock()
			time.Sleep(40 * time.Millisecond)
			o.mu.Lock()
		}
	case r.URL.Path == "/content/stuck.mp4":
		io.WriteString(w, "x")
		w.(http.Flusher).Flush()
		o.mu.Unlock()
		time.Sleep(300 * time.Millisecond)
		o.mu.Lock()
	case r.URL.Path == "/content/a.jpg":
		if r.Header.Get("Authorization") != "Bearer key1" {
			w.WriteHeader(401)
			return
		}
		io.WriteString(w, "picture")
	case r.URL.Path == "/api/v1/device/preview":
		w.WriteHeader(204)
	default:
		http.NotFound(w, r)
	}
}

func (o *fakeOrch) set(f func(o *fakeOrch)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	f(o)
}

func enabled(t *testing.T, c *Client, url, token string) {
	t.Helper()
	b, _ := json.Marshal(Settings{Enabled: true, URL: url, EnrollmentToken: token})
	if err := c.Set(b); err != nil {
		t.Fatal(err)
	}
}

func shortForget(t *testing.T, after time.Duration) {
	oa, oc := forgetAfter, forgetCount
	forgetAfter, forgetCount = after, 3
	t.Cleanup(func() { forgetAfter, forgetCount = oa, oc })
}

func TestCredentialKeptUntilRepeatedRejection(t *testing.T) {
	shortForget(t, 80*time.Millisecond)
	o := newFakeOrch(t)
	credPath := filepath.Join(t.TempDir(), "cred.json")
	c := New(Options{Logger: quiet(), CredentialPath: credPath, IPs: func() []string { return nil }})
	enabled(t, c, o.ts.URL, "tok")
	if _, err := c.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	o.set(func(o *fakeOrch) { o.unauth = "json" })
	for i := 0; i < 3; i++ { // three quick rejections: not long enough
		if _, err := c.Tick(context.Background()); !errors.Is(err, errUnauthorized) {
			t.Fatalf("tick %d: %v", i, err)
		}
	}
	if st := c.Status().(map[string]any); st["enrolled"] != true {
		t.Fatalf("forgot too early: %v", st)
	}
	time.Sleep(100 * time.Millisecond)
	c.Tick(context.Background())
	st := c.Status().(map[string]any)
	if st["enrolled"] != false || st["credential_rejected"] != true {
		t.Fatalf("not forgotten after repeated rejections: %v", st)
	}
	if _, err := os.Stat(credPath); err != nil {
		t.Fatal("credential file removed before a new enrollment:", err)
	}
	// The token was cleared after enrolling, so it keeps trying the old key;
	// when the orchestrator accepts it again, the device is back.
	if c.Get().(Settings).EnrollmentToken != "" {
		t.Fatal("token not cleared after enrolling")
	}
	if _, err := c.Tick(context.Background()); err == nil || !strings.Contains(err.Error(), "new enrollment token") {
		t.Fatalf("stale tick: %v", err)
	}
	o.set(func(o *fakeOrch) { o.unauth = "" })
	if _, err := c.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := c.Status().(map[string]any); st["enrolled"] != true || st["credential_rejected"] != nil {
		t.Fatalf("not restored: %v", st)
	}
	if o.count("POST /api/v1/enroll") != 1 {
		t.Fatalf("enrolls = %d", o.count("POST /api/v1/enroll"))
	}
}

func TestReenrollReplacesRejectedCredential(t *testing.T) {
	shortForget(t, 0)
	o := newFakeOrch(t)
	credPath := filepath.Join(t.TempDir(), "cred.json")
	c := New(Options{Logger: quiet(), CredentialPath: credPath, IPs: func() []string { return nil }})
	enabled(t, c, o.ts.URL, "tok")
	c.Tick(context.Background())
	o.set(func(o *fakeOrch) { o.unauth = "json" })
	for i := 0; i < 3; i++ {
		c.Tick(context.Background())
	}
	o.set(func(o *fakeOrch) { o.unauth = "" })
	enabled(t, c, o.ts.URL, "tok2") // an admin enters a new token
	if _, err := c.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if o.count("POST /api/v1/enroll") != 2 || c.Status().(map[string]any)["credential_rejected"] != nil {
		t.Fatalf("events %v status %v", o.events, c.Status())
	}
}

func TestProxy401DoesNotDropCredential(t *testing.T) {
	shortForget(t, 0)
	o := newFakeOrch(t)
	c := New(Options{Logger: quiet(), CredentialPath: filepath.Join(t.TempDir(), "cred.json"), IPs: func() []string { return nil }})
	enabled(t, c, o.ts.URL, "tok")
	c.Tick(context.Background())
	o.set(func(o *fakeOrch) { o.unauth = "html" })
	for i := 0; i < 5; i++ {
		_, err := c.Tick(context.Background())
		if err == nil || errors.Is(err, errUnauthorized) || !strings.Contains(err.Error(), "not from the orchestrator") {
			t.Fatalf("tick %d: %v", i, err)
		}
	}
	if st := c.Status().(map[string]any); st["enrolled"] != true {
		t.Fatalf("proxy 401 dropped the credential: %v", st)
	}
}

func TestHTTPWarning(t *testing.T) {
	c := New(Options{Logger: quiet()})
	enabled(t, c, "http://orch.lan:8443", "")
	if w, _ := c.Status().(map[string]any)["warning"].(string); !strings.Contains(w, "http://") {
		t.Fatalf("no warning: %v", c.Status())
	}
	enabled(t, c, "https://orch.example", "")
	if _, ok := c.Status().(map[string]any)["warning"]; ok {
		t.Fatal("warning for https")
	}
}

// fakeSection is a config section with a password field.
type fakeSection struct {
	name string
	vals map[string]any
	set  []string
}

func (f *fakeSection) Name() string  { return f.name }
func (f *fakeSection) Title() string { return f.name }
func (f *fakeSection) Get() any {
	out := map[string]any{}
	for k, v := range f.vals {
		out[k] = v
	}
	if out["pw"] != nil && out["pw"] != "" {
		out["pw"] = fleetapi.Masked // public view
	}
	return out
}
func (f *fakeSection) Set(raw json.RawMessage) error { f.set = append(f.set, string(raw)); return nil }
func (f *fakeSection) Status() any                   { return nil }
func (f *fakeSection) Fields() []config.Field {
	return []config.Field{{Key: "a", Type: "int"}, {Key: "b", Type: "int"}, {Key: "pw", Type: "password"}}
}

type fakeSections struct {
	secs []config.Section
	sets map[string][]string
	c    *Client
}

func (f *fakeSections) Sections() []config.Section { return f.secs }
func (f *fakeSections) Set(name string, raw json.RawMessage) error {
	if f.sets == nil {
		f.sets = map[string][]string{}
	}
	f.sets[name] = append(f.sets[name], string(raw))
	if name == "fleet" && f.c != nil {
		return f.c.Set(raw)
	}
	return nil
}

type recStore struct {
	mu   sync.Mutex
	docs []string
	err  error
}

func (s *recStore) Export() (json.RawMessage, error) { return json.RawMessage(`{}`), nil }
func (s *recStore) Import(raw json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.docs = append(s.docs, string(raw))
	return s.err
}

func TestEnrollClearsTokenThroughStore(t *testing.T) {
	o := newFakeOrch(t)
	secs := &fakeSections{}
	c := New(Options{Logger: quiet(), Sections: secs, IPs: func() []string { return nil }})
	secs.c = c
	enabled(t, c, o.ts.URL, "rne_tok")
	if _, err := c.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := c.Get().(Settings).EnrollmentToken; got != "" {
		t.Fatalf("token kept: %q", got)
	}
	if len(secs.sets["fleet"]) != 1 || strings.Contains(secs.sets["fleet"][0], "rne_tok") {
		t.Fatalf("not saved through the store: %v", secs.sets)
	}
}

func TestPushedConfigOverlaysCurrentSettings(t *testing.T) {
	o := newFakeOrch(t)
	disp := &fakeSection{name: "display", vals: map[string]any{"a": 1, "b": 2, "pw": "stored"}}
	st := &recStore{}
	c := New(Options{Logger: quiet(), Store: st, Sections: &fakeSections{secs: []config.Section{disp}}, IPs: func() []string { return nil }})
	enabled(t, c, o.ts.URL, "tok")
	o.set(func(o *fakeOrch) {
		o.hb = fleetapi.HeartbeatResponse{ConfigVersion: "v1"}
		o.config = fleetapi.DesiredConfig{Version: "v1", Config: json.RawMessage(`{"display":{"a":5},"other":{"x":1},"fleet":{"url":"evil"}}`)}
	})
	if _, err := c.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	var doc map[string]map[string]any
	if err := json.Unmarshal([]byte(st.docs[0]), &doc); err != nil {
		t.Fatal(err)
	}
	if d := doc["display"]; d["a"] != 5.0 || d["b"] != 2.0 {
		t.Fatalf("display = %v", d)
	}
	if _, ok := doc["display"]["pw"]; ok {
		t.Fatal("secret sent back instead of left out (the section keeps it)")
	}
	if doc["other"]["x"] != 1.0 || doc["fleet"] != nil {
		t.Fatalf("doc = %v", doc)
	}
}

// wholeSection is a section the orchestrator always sends in full.
type wholeSection struct{ *fakeSection }

func (wholeSection) PushedWhole() bool { return true }

// A section pushed whole replaces the room's: keys the orchestrator dropped
// (a removed schedule) don't linger.
func TestPushedWholeSectionReplaces(t *testing.T) {
	o := newFakeOrch(t)
	pres := wholeSection{&fakeSection{name: "presentation", vals: map[string]any{"playing": "a", "schedule": []any{"old"}}}}
	st := &recStore{}
	c := New(Options{Logger: quiet(), Store: st, Sections: &fakeSections{secs: []config.Section{pres}}, IPs: func() []string { return nil }})
	enabled(t, c, o.ts.URL, "tok")
	o.set(func(o *fakeOrch) {
		o.hb = fleetapi.HeartbeatResponse{ConfigVersion: "v1"}
		o.config = fleetapi.DesiredConfig{Version: "v1", Config: json.RawMessage(`{"presentation":{"playing":"b"}}`)}
	})
	if _, err := c.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st.docs[0], `"presentation":{"playing":"b"}`) {
		t.Fatalf("pushed = %s", st.docs[0])
	}
}

type orderUpdater struct {
	o   *fakeOrch
	got []fleetapi.Update
	err error
}

func (u *orderUpdater) Install(_ context.Context, up fleetapi.Update) error {
	u.got = append(u.got, up)
	return u.err
}
func (u *orderUpdater) AfterInstall() { u.o.event("reboot") }

func TestRejectedConfigDoesNotBlockUpdates(t *testing.T) {
	o := newFakeOrch(t)
	st := &recStore{err: errors.New("display: unknown field \"new_key\"")}
	upd := &orderUpdater{o: o}
	c := New(Options{Logger: quiet(), Store: st, Updater: upd, IPs: func() []string { return nil }})
	enabled(t, c, o.ts.URL, "tok")
	o.set(func(o *fakeOrch) {
		o.hb = fleetapi.HeartbeatResponse{ConfigVersion: "v2", PollSeconds: 30,
			Update: &fleetapi.Update{ReleaseID: 1, RolloutID: 1, Version: "1.1.0", BundleURL: "https://x/b.raucb"}}
		o.config = fleetapi.DesiredConfig{Version: "v2", Config: json.RawMessage(`{"display":{"new_key":1}}`)}
	})
	next, err := c.Tick(context.Background())
	if err != nil || next != 30*time.Second {
		t.Fatalf("tick: %v %v", next, err)
	}
	if len(upd.got) != 1 {
		t.Fatal("update skipped because the config failed")
	}
	if len(o.applied) != 1 || o.applied[0].Error == "" || o.applied[0].Version != "v2" {
		t.Fatalf("failure not reported: %+v", o.applied)
	}
	if s, _ := c.Status().(map[string]any)["config_error"].(string); !strings.Contains(s, "new_key") {
		t.Fatalf("status: %v", c.Status())
	}
	// The same version isn't pulled again.
	o.set(func(o *fakeOrch) { o.hb.Update = nil })
	c.Tick(context.Background())
	if n := o.count("GET /api/v1/device/config"); n != 1 {
		t.Fatalf("failed config pulled %d times", n)
	}
	// A new version is, and clears the error once it applies.
	st.err = nil
	o.set(func(o *fakeOrch) {
		o.hb.ConfigVersion = "v3"
		o.config = fleetapi.DesiredConfig{Version: "v3", Config: json.RawMessage(`{}`)}
	})
	c.Tick(context.Background())
	if _, ok := c.Status().(map[string]any)["config_error"]; ok || c.appliedVersion() != "v3" {
		t.Fatalf("status: %v", c.Status())
	}
}

func TestUpdateResultPostedBeforeReboot(t *testing.T) {
	o := newFakeOrch(t)
	upd := &orderUpdater{o: o}
	osr := filepath.Join(t.TempDir(), "os-release")
	os.WriteFile(osr, []byte("ID=debian\nIMAGE_VERSION=\"1.0.0\"\n"), 0o644)
	old := osReleasePath
	osReleasePath = osr
	t.Cleanup(func() { osReleasePath = old })

	c := New(Options{Logger: quiet(), Updater: upd, Version: "abc123", IPs: func() []string { return nil }})
	enabled(t, c, o.ts.URL, "tok")
	o.set(func(o *fakeOrch) {
		o.hb = fleetapi.HeartbeatResponse{Update: &fleetapi.Update{ReleaseID: 2, RolloutID: 3, Version: "1.1.0", BundleURL: "https://x/b.raucb"}}
	})
	if _, err := c.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	i := slices.Index(o.events, "POST /api/v1/device/update/result")
	j := slices.Index(o.events, "reboot")
	if i < 0 || j < 0 || i > j {
		t.Fatalf("order: %v", o.events)
	}
	hb := o.heartbeats[0]
	if hb.OSVersion != "1.0.0" || hb.Version != "abc123" || !slices.Contains(hb.Capabilities, fleetapi.CapOSUpdate) {
		t.Fatalf("heartbeat: %+v", hb)
	}
	// A failed install doesn't reboot.
	upd.err = errors.New("signature")
	o.set(func(o *fakeOrch) { o.events = nil })
	c.Tick(context.Background())
	if slices.Contains(o.events, "reboot") || o.results[1].Success {
		t.Fatalf("events %v results %+v", o.events, o.results)
	}
}

func TestOSVersionFallsBackAndNoUpdaterCapability(t *testing.T) {
	old := osReleasePath
	osReleasePath = filepath.Join(t.TempDir(), "missing")
	t.Cleanup(func() { osReleasePath = old })
	c := New(Options{Logger: quiet(), Version: "abc123", IPs: func() []string { return nil }})
	st := c.status()
	if st.OSVersion != "abc123" || slices.Contains(st.Capabilities, fleetapi.CapOSUpdate) {
		t.Fatalf("status: %+v", st)
	}
	c = New(Options{Logger: quiet(), Updater: NoUpdater{}, IPs: func() []string { return nil }})
	if slices.Contains(c.status().Capabilities, fleetapi.CapOSUpdate) {
		t.Fatal("NoUpdater advertised os_update")
	}
}

func TestRAUCUpdater(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "args")
	script := filepath.Join(dir, "rauc")
	os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > "+out+"\n"), 0o755)
	rebooted := false
	r := RAUCUpdater{Path: script, Reboot: func() { rebooted = true }}
	for _, bad := range []string{"http://x/b.raucb", "-x", "file:///tmp/b.raucb", ""} {
		if err := r.Install(context.Background(), fleetapi.Update{BundleURL: bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if err := r.Install(context.Background(), fleetapi.Update{BundleURL: "https://x/b.raucb"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	if string(b) != "install\n--\nhttps://x/b.raucb\n" {
		t.Fatalf("args = %q", b)
	}
	if rebooted {
		t.Fatal("rebooted during Install")
	}
	r.AfterInstall()
	if !rebooted {
		t.Fatal("AfterInstall didn't reboot")
	}
}

func TestRebootWaitsForTheWholeBatch(t *testing.T) {
	o := newFakeOrch(t)
	var selected string
	c := New(Options{Logger: quiet(), IPs: func() []string { return nil },
		SelectSource: func(n string) error { selected = n; o.event("select"); return nil },
		Reboot:       func() error { o.event("reboot"); return nil },
		Restart:      func() error { o.event("restart"); return nil },
	})
	enabled(t, c, o.ts.URL, "")
	o.set(func(o *fakeOrch) {
		o.commands = []fleetapi.Command{
			{ID: 1, Type: fleetapi.CmdReboot},
			{ID: 2, Type: fleetapi.CmdSelectSource, Args: json.RawMessage(`{"source":"AirPlay"}`)},
			{ID: 3, Type: fleetapi.CmdRestart},
		}
	})
	if err := c.pollOnce(context.Background(), c.snapshot(), &Credential{URL: o.ts.URL, APIKey: "k"}); err != nil {
		t.Fatal(err)
	}
	if selected != "AirPlay" {
		t.Fatal("select_source after reboot was lost")
	}
	last := slices.Index(o.events, "result 3")
	if r := slices.Index(o.events, "reboot"); r < last || last < 0 {
		t.Fatalf("reboot before all results: %v", o.events)
	}
	if r := slices.Index(o.events, "restart"); r < last {
		t.Fatalf("restart before all results: %v", o.events)
	}
}

func TestPresentationCommand(t *testing.T) {
	var got []fleetapi.PresentationArgs
	c := New(Options{Logger: quiet(), IPs: func() []string { return nil },
		Control: func(a fleetapi.PresentationArgs) error { got = append(got, a); return nil }})
	if !slices.Contains(c.capabilities(), fleetapi.CmdPresentation) {
		t.Fatal("presentation not advertised")
	}
	res, _ := c.execute(context.Background(), nil, nil, fleetapi.Command{Type: fleetapi.CmdPresentation, Args: json.RawMessage(`{"action":"play","id":"w","minutes":30}`)})
	if !res.OK || len(got) != 1 || got[0].ID != "w" || got[0].Minutes != 30 || got[0].By != "orchestrator" {
		t.Fatalf("%+v %+v", res, got)
	}
	if res, _ := c.execute(context.Background(), nil, nil, fleetapi.Command{Type: fleetapi.CmdPresentation, Args: json.RawMessage(`{}`)}); res.OK {
		t.Fatal("no action accepted")
	}
}

func TestIdentify(t *testing.T) {
	var got []time.Duration
	c := New(Options{Logger: quiet(), IPs: func() []string { return nil },
		Identify: func(_ context.Context, d time.Duration) error { got = append(got, d); return nil }})
	if !slices.Contains(c.capabilities(), fleetapi.CmdIdentify) {
		t.Fatal("identify not advertised")
	}
	for _, args := range []string{``, `null`, `{}`, `{"seconds":30}`, `{"seconds":1}`, `{"seconds":600}`} {
		res, _ := c.execute(context.Background(), nil, nil, fleetapi.Command{Type: fleetapi.CmdIdentify, Args: json.RawMessage(args)})
		if !res.OK {
			t.Fatalf("%s: %+v", args, res)
		}
	}
	want := []time.Duration{15, 15, 15, 30, 5, 120}
	for i := range want {
		want[i] *= time.Second
	}
	if !slices.Equal(got, want) {
		t.Fatalf("durations = %v", got)
	}
	if res, _ := c.execute(context.Background(), nil, nil, fleetapi.Command{Type: fleetapi.CmdIdentify, Args: json.RawMessage(`{"seconds":"x"}`)}); res.OK {
		t.Fatal("bad args accepted")
	}
	c = New(Options{Logger: quiet()})
	if slices.Contains(c.capabilities(), fleetapi.CmdIdentify) {
		t.Fatal("identify advertised without support")
	}
}

func TestNoScreen(t *testing.T) {
	o := newFakeOrch(t)
	var snapErr error
	shots := 0
	jpeg := []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00")
	c := New(Options{Logger: quiet(), IPs: func() []string { return nil },
		Snapshot: func(context.Context) ([]byte, error) {
			shots++
			if snapErr != nil {
				return nil, snapErr
			}
			return jpeg, nil
		}})
	snapErr = fmt.Errorf("screenshot: %w", errors.New("no screen connected"))
	if d := c.status().Display; d != fleetapi.DisplayNone {
		t.Fatalf("display = %q", d)
	}
	c.status() // cached: no second probe
	if shots != 1 {
		t.Fatalf("shots = %d", shots)
	}
	cred := &Credential{URL: o.ts.URL, APIKey: "k"}
	hc, _ := httpClient(Settings{})
	res, _ := c.execute(context.Background(), hc, cred, fleetapi.Command{Type: fleetapi.CmdPreview})
	if res.OK || !strings.Contains(res.Error, "no screen") || o.count("PUT /api/v1/device/preview") != 0 {
		t.Fatalf("res %+v events %v", res, o.events)
	}
	snapErr = nil
	if res, _ := c.execute(context.Background(), hc, cred, fleetapi.Command{Type: fleetapi.CmdPreview}); !res.OK {
		t.Fatalf("res %+v", res)
	}
	if d := c.status().Display; d != fleetapi.DisplayOK || o.count("PUT /api/v1/device/preview") != 1 {
		t.Fatalf("display = %q events %v", d, o.events)
	}
	// Another error says nothing about the monitor.
	snapErr = errors.New("grim crashed")
	c.execute(context.Background(), hc, cred, fleetapi.Command{Type: fleetapi.CmdPreview})
	if d := c.status().Display; d != fleetapi.DisplayOK {
		t.Fatalf("display = %q", d)
	}
	if New(Options{Logger: quiet(), IPs: func() []string { return nil }}).status().Display != "" {
		t.Fatal("display reported without a snapshot function")
	}
}

func TestEnrollNonceStablePerToken(t *testing.T) {
	c := &Client{}
	a, b := c.enrollNonceFor("tok1"), c.enrollNonceFor("tok1")
	if a != b || len(a) < 16 || len(a) > 200 {
		t.Fatalf("nonce %q then %q", a, b)
	}
	if c.enrollNonceFor("tok2") == a {
		t.Fatal("a new token kept the old nonce")
	}
}

func TestDownloadContent(t *testing.T) {
	o := newFakeOrch(t)
	c := New(Options{Logger: quiet(), CredentialPath: filepath.Join(t.TempDir(), "cred.json"), IPs: func() []string { return nil }})
	var buf strings.Builder
	if err := c.Download(context.Background(), "a.jpg", &buf); !errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("before enrolling: %v", err)
	}
	enabled(t, c, o.ts.URL, "tok")
	if _, err := c.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Download(context.Background(), "a.jpg", &buf); err != nil || buf.String() != "picture" {
		t.Fatalf("%q %v", buf.String(), err)
	}
	if err := c.Download(context.Background(), "missing.jpg", &buf); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("missing file: %v", err)
	}
}

func TestDownloadStall(t *testing.T) {
	old := downloadStall
	downloadStall = 100 * time.Millisecond
	t.Cleanup(func() { downloadStall = old })
	o := newFakeOrch(t)
	c := New(Options{Logger: quiet(), CredentialPath: filepath.Join(t.TempDir(), "cred.json"), IPs: func() []string { return nil }})
	enabled(t, c, o.ts.URL, "tok")
	if _, err := c.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	if err := c.Download(context.Background(), "slow.mp4", &buf); err != nil || buf.String() != "xxxxxx" {
		t.Fatalf("slow but moving: %q %v", buf.String(), err)
	}
	if err := c.Download(context.Background(), "stuck.mp4", &buf); !errors.Is(err, errDownloadStalled) {
		t.Fatalf("stuck: %v", err)
	}
}
