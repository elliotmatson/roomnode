package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/fleet"
	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

type harness struct {
	t     *testing.T
	srv   *Server
	ts    *httptest.Server
	admin string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	s, err := New(Options{
		DBPath:        filepath.Join(dir, "o.db"),
		ContentDir:    filepath.Join(dir, "content"),
		AdminPassword: "hunter2",
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(func() { ts.Close(); s.Close() })
	h := &harness{t: t, srv: s, ts: ts}
	var lr struct{ Token string }
	h.do("POST", "/api/v1/login", "", map[string]string{"password": "hunter2"}, 200, &lr)
	h.admin = lr.Token
	return h
}

// do sends JSON and decodes JSON, failing the test on an unexpected status.
func (h *harness) do(method, path, token string, body any, want int, out any) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, h.ts.URL+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		h.t.Fatalf("%s %s: got %d want %d: %s", method, path, resp.StatusCode, want, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			h.t.Fatalf("%s %s: decode: %v: %s", method, path, err, b)
		}
	}
}

func (h *harness) token(reusable bool, groups ...string) string {
	var ti tokenInfo
	h.do("POST", "/api/v1/enrollment-tokens", h.admin, tokenReq{Reusable: reusable, Groups: groups}, 201, &ti)
	return ti.Token
}

func (h *harness) enroll(tok string) fleetapi.EnrollResponse {
	var er fleetapi.EnrollResponse
	h.do("POST", "/api/v1/enroll", "", fleetapi.EnrollRequest{Token: tok, Hostname: "nuc"}, 200, &er)
	return er
}

func TestHealthAndAdminAuth(t *testing.T) {
	h := newHarness(t)
	h.do("GET", "/healthz", "", nil, 200, nil)
	h.do("GET", "/api/v1/devices", "", nil, 401, nil)
	h.do("GET", "/api/v1/devices", "wrong", nil, 401, nil)
	h.do("POST", "/api/v1/login", "", map[string]string{"password": "nope"}, 401, nil)
	var devs []fleetapi.Device
	h.do("GET", "/api/v1/devices", h.admin, nil, 200, &devs)
	if len(devs) != 0 {
		t.Fatalf("devices = %v", devs)
	}
}

func TestEnrollmentTokenSingleUse(t *testing.T) {
	h := newHarness(t)
	tok := h.token(false)
	er := h.enroll(tok)
	if er.DeviceID == "" || er.APIKey == "" {
		t.Fatalf("bad enroll response %+v", er)
	}
	h.do("POST", "/api/v1/enroll", "", fleetapi.EnrollRequest{Token: tok, Hostname: "x"}, 403, nil)
	h.do("POST", "/api/v1/enroll", "", fleetapi.EnrollRequest{Token: "rne_bogus"}, 403, nil)

	// Concurrent claims of one single-use token: exactly one wins.
	tok2 := h.token(false)
	var mu sync.Mutex
	codes := map[int]int{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, _ := json.Marshal(fleetapi.EnrollRequest{Token: tok2, Hostname: "race"})
			resp, err := http.Post(h.ts.URL+"/api/v1/enroll", "application/json", bytes.NewReader(b))
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			mu.Lock()
			codes[resp.StatusCode]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes[200] != 1 || codes[403] != 7 {
		t.Fatalf("concurrent enroll codes = %v", codes)
	}

	// Reusable tokens work repeatedly; credential is stored hashed.
	rt := h.token(true, "lobby")
	a, b := h.enroll(rt), h.enroll(rt)
	if a.DeviceID == b.DeviceID {
		t.Fatal("reusable token produced the same device")
	}
	var n int
	h.srv.db.QueryRow(`SELECT COUNT(*) FROM devices WHERE key_hash=?`, a.APIKey).Scan(&n)
	if n != 0 {
		t.Fatal("api key stored in plaintext")
	}
	var d fleetapi.Device
	h.do("GET", "/api/v1/devices/"+a.DeviceID, h.admin, nil, 200, &d)
	if !reflect.DeepEqual(d.Groups, []string{"lobby"}) {
		t.Fatalf("groups from token = %v", d.Groups)
	}
	// Device endpoints reject bad credentials.
	h.do("POST", "/api/v1/device/heartbeat", "rnd_wrong", fleetapi.Heartbeat{}, 401, nil)
}

func TestExpiredToken(t *testing.T) {
	h := newHarness(t)
	var ti tokenInfo
	h.do("POST", "/api/v1/enrollment-tokens", h.admin, tokenReq{ExpiresIn: "-1s"}, 201, &ti)
	h.do("POST", "/api/v1/enroll", "", fleetapi.EnrollRequest{Token: ti.Token}, 403, nil)
}

func TestMergeLayers(t *testing.T) {
	global := json.RawMessage(`{"display":{"rotation":0,"overscan":false},"nut":{"enabled":false},"web":{"url":"https://a"}}`)
	group := json.RawMessage(`{"display":{"rotation":90},"nut":{"enabled":true,"ups":["a","b"]}}`)
	device := json.RawMessage(`{"nut":{"ups":["c"]},"web":null}`)
	got, err := MergeLayers(global, group, nil, device)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"display": map[string]any{"rotation": 90.0, "overscan": false},
		"nut":     map[string]any{"enabled": true, "ups": []any{"c"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merge = %#v", got)
	}
	// Inputs are not mutated through shared maps, and versions are stable.
	v1, _, _ := ConfigVersion(got)
	again, _ := MergeLayers(global, group, device)
	v2, _, _ := ConfigVersion(again)
	if v1 != v2 {
		t.Fatal("version not stable")
	}
	if _, err := MergeLayers(json.RawMessage(`[1]`)); err == nil {
		t.Fatal("non-object layer accepted")
	}
}

func TestLayeredConfigEndpoint(t *testing.T) {
	h := newHarness(t)
	h.do("PUT", "/api/v1/global-config", h.admin, map[string]any{"display": map[string]any{"rotation": 0, "idle": "logo"}}, 200, nil)
	// Two profiles for the room's tags; the one higher in the list wins.
	h.do("PUT", "/api/v1/profiles/low", h.admin, map[string]any{"name": "Low", "tags": []string{"low"}, "config": map[string]any{"display": map[string]any{"rotation": 90, "idle": "clock"}}}, 200, nil)
	h.do("PUT", "/api/v1/profiles/high", h.admin, map[string]any{"name": "High", "position": 1, "tags": []string{"high"}, "config": map[string]any{"display": map[string]any{"rotation": 270}}}, 200, nil)
	h.do("PUT", "/api/v1/profiles/bad", h.admin, map[string]any{"name": "Bad", "config": []int{1}}, 400, nil)
	h.do("PUT", "/api/v1/profiles/x", h.admin, map[string]any{"name": "Bad tag", "tags": []string{"../x"}}, 400, nil)
	h.do("PUT", "/api/v1/groups/old", h.admin, map[string]any{}, 410, nil)
	var ps []profile
	h.do("GET", "/api/v1/profiles", h.admin, nil, 200, &ps)
	if len(ps) != 2 || ps[0].ID != "high" || ps[1].Position != 2 {
		t.Fatalf("profiles = %+v", ps)
	}
	er := h.enroll(h.token(false, "high", "low"))

	var dc fleetapi.DesiredConfig
	h.do("GET", "/api/v1/device/config", er.APIKey, nil, 200, &dc)
	var doc map[string]map[string]any
	json.Unmarshal(dc.Config, &doc)
	if doc["display"]["rotation"] != 270.0 || doc["display"]["idle"] != "clock" {
		t.Fatalf("profile order merge wrong: %v", doc)
	}
	h.do("PATCH", "/api/v1/devices/"+er.DeviceID, h.admin, map[string]any{"config": map[string]any{"display": map[string]any{"rotation": 180}}}, 200, nil)
	var dc2 fleetapi.DesiredConfig
	h.do("GET", "/api/v1/device/config", er.APIKey, nil, 200, &dc2)
	json.Unmarshal(dc2.Config, &doc)
	if doc["display"]["rotation"] != 180.0 || dc2.Version == dc.Version {
		t.Fatalf("device layer not applied: %v %s", doc, dc2.Version)
	}
}

func TestRolloutStageMath(t *testing.T) {
	const n = 2000
	prev := 0
	for _, pct := range []int{1, 10, 50, 100} {
		in := 0
		for i := range n {
			id := fmt.Sprintf("dev_%d", i)
			if InStage(7, id, pct) {
				in++
			} else if pct == 100 {
				t.Fatal("100% must include everyone")
			}
			// Monotonic: anyone in a smaller stage is in every larger one.
			for _, smaller := range []int{1, 10, 50} {
				if smaller < pct && InStage(7, id, smaller) && !InStage(7, id, pct) {
					t.Fatalf("%s in %d%% but not %d%%", id, smaller, pct)
				}
			}
		}
		frac := float64(in) / n * 100
		if frac < float64(pct)-4 || frac > float64(pct)+4 {
			t.Fatalf("stage %d%% selected %.1f%%", pct, frac)
		}
		if in < prev {
			t.Fatal("not monotonic")
		}
		prev = in
	}
	if RolloutBucket(1, "a") != RolloutBucket(1, "a") {
		t.Fatal("bucket not stable")
	}
	if !validStages([]int{5, 25, 100}) || validStages([]int{50, 10}) || validStages([]int{0, 100}) || validStages(nil) || validStages([]int{150}) {
		t.Fatal("validStages")
	}
	cases := []struct {
		f, s int
		th   float64
		want bool
	}{{0, 10, 0.2, false}, {1, 9, 0.2, false}, {2, 8, 0.2, true}, {1, 0, 0.5, true}, {1, 3, 0.5, false}}
	for _, c := range cases {
		if got := ShouldHalt(c.f, c.s, c.th); got != c.want {
			t.Errorf("ShouldHalt(%d,%d,%v)=%v", c.f, c.s, c.th, got)
		}
	}
}

func TestRolloutFlowAndHalt(t *testing.T) {
	h := newHarness(t)
	tok := h.token(true, "pilot")
	var devs []fleetapi.EnrollResponse
	for range 4 {
		devs = append(devs, h.enroll(tok))
	}
	other := h.enroll(h.token(false)) // not in group
	var rel release
	h.do("POST", "/api/v1/releases", h.admin, release{Version: "1.1.0", BundleURL: "https://example.invalid/r-1.1.0.raucb"}, 201, &rel)
	var ro rollout
	h.do("POST", "/api/v1/rollouts", h.admin, map[string]any{"release_id": rel.ID, "group": "pilot", "stages": []int{100}, "failure_threshold": 0.5}, 201, &ro)
	h.do("POST", "/api/v1/rollouts", h.admin, map[string]any{"release_id": rel.ID, "stages": []int{50, 10}}, 400, nil)

	hb := func(er fleetapi.EnrollResponse, ver string) *fleetapi.Update {
		var resp fleetapi.HeartbeatResponse
		h.do("POST", "/api/v1/device/heartbeat", er.APIKey, fleetapi.Heartbeat{Status: fleetapi.Status{Hostname: "n", Version: ver, Capabilities: []string{CapOSUpdate}}}, 200, &resp)
		return resp.Update
	}
	if u := hb(other, "1.0.0"); u != nil {
		t.Fatal("device outside group got update")
	}
	if u := hb(devs[0], "1.1.0"); u != nil {
		t.Fatal("device already on version got update")
	}
	u := hb(devs[1], "1.0.0")
	if u == nil || u.Version != "1.1.0" || u.RolloutID != ro.ID {
		t.Fatalf("update = %+v", u)
	}
	if hb(devs[1], "1.0.0") == nil {
		t.Fatal("pending update should be re-offered until a result is reported")
	}
	h.do("POST", "/api/v1/device/update/result", devs[1].APIKey, fleetapi.UpdateResult{RolloutID: ro.ID, ReleaseID: rel.ID, Success: true}, 204, nil)
	if hb(devs[1], "1.0.0") != nil {
		t.Fatal("update re-offered after success")
	}
	u = hb(devs[2], "1.0.0")
	h.do("POST", "/api/v1/device/update/result", devs[2].APIKey, fleetapi.UpdateResult{RolloutID: u.RolloutID, Success: false, Error: "boom"}, 204, nil)
	// 1 failed / 2 reported = 0.5 >= threshold -> halted.
	var ros []rollout
	h.do("GET", "/api/v1/rollouts", h.admin, nil, 200, &ros)
	if ros[0].State != "halted" || ros[0].Counts["failed"] != 1 || ros[0].Counts["succeeded"] != 1 {
		t.Fatalf("rollout = %+v", ros[0])
	}
	if hb(devs[3], "1.0.0") != nil {
		t.Fatal("halted rollout still offering updates")
	}
}

func TestStagedAdvance(t *testing.T) {
	h := newHarness(t)
	var rel release
	h.do("POST", "/api/v1/releases", h.admin, release{Version: "2", BundleURL: "https://x/b"}, 201, &rel)
	var ro rollout
	h.do("POST", "/api/v1/rollouts", h.admin, map[string]any{"release_id": rel.ID, "stages": []int{1, 100}}, 201, &ro)
	h.do("POST", "/api/v1/rollouts/"+fmt.Sprint(ro.ID)+"/advance", h.admin, nil, 200, &ro)
	if ro.Stage != 1 || ro.State != "active" {
		t.Fatalf("%+v", ro)
	}
	h.do("POST", "/api/v1/rollouts/"+fmt.Sprint(ro.ID)+"/advance", h.admin, nil, 200, &ro)
	if ro.State != "done" {
		t.Fatalf("%+v", ro)
	}
	h.do("POST", "/api/v1/rollouts/"+fmt.Sprint(ro.ID)+"/advance", h.admin, nil, 409, nil)
}

func TestContentUploadAndServe(t *testing.T) {
	h := newHarness(t)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "slide1.png")
	fw.Write([]byte("\x89PNG fake"))
	mw.Close()
	req, _ := http.NewRequest("POST", h.ts.URL+"/api/v1/content", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+h.admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("upload: %v %v", err, resp.Status)
	}
	resp.Body.Close()
	h.do("GET", "/content/slide1.png", "", nil, 401, nil)
	er := h.enroll(h.token(false))
	req, _ = http.NewRequest("GET", h.ts.URL+"/content/slide1.png", nil)
	req.Header.Set("Authorization", "Bearer "+er.APIKey)
	resp, _ = http.DefaultClient.Do(req)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "\x89PNG fake" || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("serve: %d %q %s", resp.StatusCode, b, resp.Header.Get("Content-Type"))
	}
	h.do("GET", "/content/..%2Fo.db", er.APIKey, nil, 404, nil)
}

func TestUIRequiresLogin(t *testing.T) {
	h := newHarness(t)
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ := c.Get(h.ts.URL + "/ui/")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("ui without login: %d", resp.StatusCode)
	}
	h.enroll(h.token(false))
	for _, p := range []string{"/ui/", "/ui/tags", "/ui/profiles", "/ui/tokens", "/ui/releases", "/ui/content"} {
		req, _ := http.NewRequest("GET", h.ts.URL+p, nil)
		req.AddCookie(&http.Cookie{Name: "roomnode_admin", Value: h.admin})
		resp, err := c.Do(req)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: %v %d", p, err, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

// ---- end-to-end with the real fleet client ----

type memStore struct {
	mu  sync.Mutex
	doc map[string]json.RawMessage
	err error
}

func (m *memStore) Export() (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return json.Marshal(m.doc)
}

func (m *memStore) Import(raw json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	var in map[string]json.RawMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		return err
	}
	for k, v := range in {
		m.doc[k] = v
	}
	return nil
}

type fakeUpdater struct {
	mu  sync.Mutex
	got []fleetapi.Update
}

func (f *fakeUpdater) Install(_ context.Context, u fleetapi.Update) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, u)
	return nil
}

func TestEndToEndFleetClient(t *testing.T) {
	h := newHarness(t)
	h.do("PUT", "/api/v1/global-config", h.admin, map[string]any{
		"display": map[string]any{"rotation": 90},
		"fleet":   map[string]any{"url": "https://evil.invalid"}, // must be ignored by the device
	}, 200, nil)
	tok := h.token(false, "lobby")

	store := &memStore{doc: map[string]json.RawMessage{}}
	upd := &fakeUpdater{}
	credPath := filepath.Join(t.TempDir(), "state", "fleet-credential.json")
	newClient := func() *fleet.Client {
		return fleet.New(fleet.Options{
			CredentialPath: credPath, Store: store, Updater: upd, Version: "1.0.0", Model: "NUC",
			CurrentSource: func() string { return "AirPlay" },
			Addons:        func() map[string]string { return map[string]string{"satellite": "running"} },
			IPs:           func() []string { return []string{"10.0.0.5"} },
			Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
	}
	c := newClient()
	settings, _ := json.Marshal(fleet.Settings{Enabled: true, URL: h.ts.URL + "/", EnrollmentToken: tok})
	if err := c.Set(settings); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if string(store.doc["display"]) != `{"rotation":90}` {
		t.Fatalf("config not applied: %s", store.doc)
	}
	if _, ok := store.doc["fleet"]; ok {
		t.Fatal("fleet section must not be imported from orchestrator")
	}

	var devs []fleetapi.Device
	h.do("GET", "/api/v1/devices", h.admin, nil, 200, &devs)
	if len(devs) != 1 {
		t.Fatalf("devices = %d", len(devs))
	}
	d := devs[0]
	if d.Model != "NUC" || d.CurrentSource != "AirPlay" || d.Addons["satellite"] != "running" || d.IPs[0] != "10.0.0.5" || d.Version != "1.0.0" {
		t.Fatalf("inventory = %+v", d)
	}
	if d.AppliedConfigVersion == "" || d.AppliedConfigVersion != d.DesiredConfigVersion {
		t.Fatalf("applied %q desired %q", d.AppliedConfigVersion, d.DesiredConfigVersion)
	}

	// Config change propagates on the next tick.
	h.do("PATCH", "/api/v1/devices/"+d.ID, h.admin, map[string]any{"config": map[string]any{"display": map[string]any{"rotation": 180}}}, 200, nil)
	// A restarted client reuses the stored credential (token is single-use and spent).
	c = newClient()
	c.Set(settings)
	if _, err := c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if string(store.doc["display"]) != `{"rotation":180}` {
		t.Fatalf("config change not applied: %s", store.doc["display"])
	}

	// Import failure is reported, not marked applied.
	store.err = fmt.Errorf("display: rotation must be 0/90/180/270")
	h.do("PATCH", "/api/v1/devices/"+d.ID, h.admin, map[string]any{"config": map[string]any{"display": map[string]any{"rotation": 45}}}, 200, nil)
	if _, err := c.Tick(ctx); err != nil {
		t.Fatal("a config the device rejects must not fail the sync:", err)
	}
	if st := c.Status().(map[string]any); st["config_error"] == nil {
		t.Fatalf("config error not shown on the device: %v", st)
	}
	h.do("GET", "/api/v1/devices/"+d.ID, h.admin, nil, 200, &d)
	if d.ConfigError == "" || d.AppliedConfigVersion == d.DesiredConfigVersion {
		t.Fatalf("error not recorded: %+v", d)
	}
	store.err = nil

	// Update instruction is handed to the Updater and the result reported.
	var rel release
	h.do("POST", "/api/v1/releases", h.admin, release{Version: "1.1.0", BundleURL: "https://x/1.1.0.raucb"}, 201, &rel)
	h.do("POST", "/api/v1/rollouts", h.admin, map[string]any{"release_id": rel.ID, "group": "lobby", "stages": []int{100}}, 201, nil)
	if _, err := c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(upd.got) != 1 || upd.got[0].BundleURL != "https://x/1.1.0.raucb" {
		t.Fatalf("updater calls = %+v", upd.got)
	}
	var ros []rollout
	h.do("GET", "/api/v1/rollouts", h.admin, nil, 200, &ros)
	if ros[0].Counts["succeeded"] != 1 {
		t.Fatalf("result not recorded: %+v", ros[0])
	}

	// Deleting the device makes the client drop its credential and need a new token.
	h.do("DELETE", "/api/v1/devices/"+d.ID, h.admin, nil, 204, nil)
	if _, err := c.Tick(ctx); err == nil {
		t.Fatal("expected unauthorized")
	}
	if _, err := c.Tick(ctx); err == nil {
		t.Fatal("re-enroll with spent token should fail")
	}
	// One rejection isn't enough to drop the credential (a proxy could
	// have answered); it is kept until rejected repeatedly over minutes.
	if st := c.Status().(map[string]any); st["enrolled"] != true {
		t.Fatalf("status = %v", st)
	}
}

// Large uploads and downloads get long I/O deadlines; everything else short.
func TestIODeadlines(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		read, write  time.Duration
	}{
		{"GET", "/ui/", readDeadline, writeDeadline},
		{"GET", "/api/v1/device/commands", readDeadline, maxPollWait + 30*time.Second},
		{"POST", "/ui/content", uploadDeadline, uploadDeadline + time.Minute},
		{"POST", "/api/v1/content", uploadDeadline, uploadDeadline + time.Minute},
		{"GET", "/content/a.png", readDeadline, contentDeadline},
		{"PUT", "/ui/presentations/import", bundleDeadline, bundleDeadline + 10*time.Minute},
		{"GET", "/ui/presentations/7/export", readDeadline, bundleDeadline},
		{"POST", "/ui/presentations/7/export", readDeadline, writeDeadline},
		{"GET", "/ui/presentations/7", readDeadline, writeDeadline},
	} {
		r, w := ioDeadlines(httptest.NewRequest(tc.method, tc.path, nil))
		if r != tc.read || w != tc.write {
			t.Errorf("%s %s: read %v write %v", tc.method, tc.path, r, w)
		}
	}
}
