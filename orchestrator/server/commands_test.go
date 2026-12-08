package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/fleet"
	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// ---- a device-side config store with one schema'd section ----

type testSection struct {
	mu   sync.Mutex
	name string
	vals map[string]any
}

func (s *testSection) Name() string  { return s.name }
func (s *testSection) Title() string { return "Display" }
func (s *testSection) Group() string { return "Screen" }
func (s *testSection) Status() any   { return nil }

// Get is the public view: secrets masked, as the masked wrapper in
// cmd/roomnoded does.
func (s *testSection) Get() any {
	out := s.stored()
	if _, ok := out["api_key"]; ok {
		out["api_key"] = fleetapi.Masked
	}
	return out
}

func (s *testSection) stored() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]any{}
	for k, v := range s.vals {
		out[k] = v
	}
	return out
}
func (s *testSection) Fields() []config.Field {
	return []config.Field{
		{Key: "hostname", Label: "Name", Type: "string", Required: true},
		{Key: "rotation", Label: "Rotation", Type: "select", Options: []string{"0", "90", "180", "270"}},
		{Key: "overscan", Label: "Overscan", Type: "bool"},
		{Key: "api_key", Label: "API key", Type: "password"},
		{Key: "tags", Label: "Tags", Type: "list"},
		{Key: "ports", Label: "Ports", Type: "table", Columns: []config.Field{
			{Key: "name", Label: "Name", Type: "string"},
			{Key: "port", Label: "Port", Type: "int"},
		}},
		// A type this orchestrator can't draw: never in a form, never sent.
		{Key: "layout", Label: "Layout", Type: "matrix"},
	}
}

// Set decodes over the current values, like the real add-on sections: a
// secret left out keeps its stored value.
func (s *testSection) Set(raw json.RawMessage) error {
	v := s.stored()
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	if r, ok := v["rotation"].(string); ok && r != "0" && r != "90" && r != "180" && r != "270" {
		return fmt.Errorf("rotation must be 0, 90, 180 or 270")
	}
	if h, _ := v["hostname"].(string); h == "" {
		return errors.New("hostname is required")
	}
	s.mu.Lock()
	s.vals = v
	s.mu.Unlock()
	return nil
}

type testSections struct{ secs []config.Section }

func (t *testSections) Sections() []config.Section { return t.secs }
func (t *testSections) Set(name string, raw json.RawMessage) error {
	for _, s := range t.secs {
		if s.Name() == name {
			return s.Set(raw)
		}
	}
	return fmt.Errorf("no section %s", name)
}

func tinyPNG() []byte {
	var b bytes.Buffer
	png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	return b.Bytes()
}

// device runs a real fleet client against the harness.
type device struct {
	id      string
	display *testSection
	mu      sync.Mutex
	shown   string
}

func (h *harness) startDevice(t *testing.T) *device {
	t.Helper()
	d := &device{display: &testSection{name: "display", vals: map[string]any{"hostname": "hall", "rotation": "0", "api_key": "topsecret", "layout": map[string]any{"a": 1.0}}}}
	fleetSec := &testSection{name: "fleet", vals: map[string]any{"hostname": "x"}}
	c := fleet.New(fleet.Options{
		CredentialPath: filepath.Join(t.TempDir(), "cred.json"),
		Store:          &memStore{doc: map[string]json.RawMessage{}},
		Version:        "2.0.0",
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Interval:       time.Second,
		CurrentSource:  func() string { d.mu.Lock(); defer d.mu.Unlock(); return d.shown },
		ListSources: func() []fleetapi.Source {
			return []fleetapi.Source{{Name: "HDMI 1", Kind: "hdmi"}, {Name: "AirPlay", Kind: "airplay"}}
		},
		SelectSource: func(n string) error {
			if n == "Broken" {
				return errors.New("no such source")
			}
			d.mu.Lock()
			d.shown = n
			d.mu.Unlock()
			return nil
		},
		Snapshot: func(context.Context) ([]byte, error) { return tinyPNG(), nil },
		Sections: &testSections{secs: []config.Section{d.display, fleetSec}},
	})
	settings, _ := json.Marshal(fleet.Settings{Enabled: true, URL: h.ts.URL, EnrollmentToken: h.token(false)})
	if err := c.Set(settings); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	// Wait until it has enrolled and holds the command channel open.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var devs []fleetapi.Device
		h.do("GET", "/api/v1/devices", h.admin, nil, 200, &devs)
		if len(devs) == 1 && devs[0].Live {
			d.id = devs[0].ID
			return d
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("device never connected")
	return nil
}

func (h *harness) command(id, typ string, args any) commandInfo {
	h.t.Helper()
	var c commandInfo
	h.do("POST", "/api/v1/devices/"+id+"/commands?wait=5s", h.admin, map[string]any{"type": typ, "args": args}, 201, &c)
	return c
}

func TestCommandChannel(t *testing.T) {
	h := newHarness(t)
	d := h.startDevice(t)

	// Delivery and acknowledgement are quick (long-poll, not the heartbeat).
	start := time.Now()
	c := h.command(d.id, fleetapi.CmdSelectSource, fleetapi.SelectSourceArgs{Source: "HDMI 1"})
	if c.State != "done" || c.Message != "Now showing HDMI 1" {
		t.Fatalf("select_source: %+v", c)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("command took %v", el)
	}
	d.mu.Lock()
	shown := d.shown
	d.mu.Unlock()
	if shown != "HDMI 1" {
		t.Fatalf("source not switched: %q", shown)
	}

	// Device-side errors come back as failed with the reason.
	if c := h.command(d.id, fleetapi.CmdSelectSource, fleetapi.SelectSourceArgs{Source: "Broken"}); c.State != "failed" || !strings.Contains(c.Message, "no such source") {
		t.Fatalf("broken source: %+v", c)
	}
	// Hooks the device doesn't have are reported as unsupported.
	if c := h.command(d.id, fleetapi.CmdIdentify, nil); c.State != "failed" || !strings.Contains(c.Message, "not supported") {
		t.Fatalf("identify: %+v", c)
	}
	// The server validates arguments before queueing.
	h.do("POST", "/api/v1/devices/"+d.id+"/commands", h.admin, map[string]any{"type": "select_source"}, 400, nil)
	h.do("POST", "/api/v1/devices/"+d.id+"/commands", h.admin, map[string]any{"type": "format_disk"}, 400, nil)
	h.do("POST", "/api/v1/devices/"+d.id+"/commands", h.admin, map[string]any{"type": "set_section", "args": map[string]any{"section": "fleet", "values": map[string]any{}}}, 400, nil)
	h.do("POST", "/api/v1/devices/nope/commands", h.admin, map[string]any{"type": "identify"}, 404, nil)
	h.do("POST", "/api/v1/devices/"+d.id+"/commands", "", map[string]any{"type": "identify"}, 401, nil)

	// Capabilities and sources reach the inventory after the post-command heartbeat.
	var dev fleetapi.Device
	waitFor(t, func() bool {
		h.do("GET", "/api/v1/devices/"+d.id, h.admin, nil, 200, &dev)
		return dev.CurrentSource == "HDMI 1" && len(dev.Sources) == 2
	})
	caps := strings.Join(dev.Capabilities, ",")
	for _, want := range []string{"select_source", "set_section", "preview"} {
		if !strings.Contains(caps, want) {
			t.Fatalf("capabilities %q lack %s", caps, want)
		}
	}
	if strings.Contains(caps, "identify") || strings.Contains(caps, "reboot") {
		t.Fatalf("capabilities %q claim missing hooks", caps)
	}

	var list []commandInfo
	h.do("GET", "/api/v1/devices/"+d.id+"/commands", h.admin, nil, 200, &list)
	if len(list) != 3 || list[0].CreatedBy != "admin" {
		t.Fatalf("history: %+v", list)
	}
}

func TestSchemaReportAndSetSection(t *testing.T) {
	h := newHarness(t)
	d := h.startDevice(t)

	var rep fleetapi.SchemaReport
	var secs []fleetapi.SectionSchema
	waitFor(t, func() bool {
		h.do("GET", "/api/v1/devices/"+d.id+"/schema", h.admin, nil, 200, &rep)
		secs = rep.Sections
		return len(secs) > 0
	})
	if len(secs) != 1 || secs[0].Name != "display" || secs[0].Group != "Screen" || len(secs[0].Fields) != 7 {
		t.Fatalf("schema: %+v", secs)
	}
	if secs[0].Values["api_key"] != fleetapi.Masked || secs[0].Values["hostname"] != "hall" {
		t.Fatalf("values not masked: %v", secs[0].Values)
	}
	var hash string
	h.srv.db.QueryRow(`SELECT schema_hash FROM devices WHERE id=?`, d.id).Scan(&hash)

	// Validation errors from the device are reported back.
	bad := h.command(d.id, fleetapi.CmdSetSection, fleetapi.SetSectionArgs{Section: "display", Values: map[string]any{"rotation": "45"}})
	if bad.State != "failed" || !strings.Contains(bad.Message, "rotation must be") {
		t.Fatalf("bad set_section: %+v", bad)
	}
	if c := h.command(d.id, fleetapi.CmdSetSection, fleetapi.SetSectionArgs{Section: "nope", Values: map[string]any{}}); c.State != "failed" || !strings.Contains(c.Message, "no settings called") {
		t.Fatalf("unknown section: %+v", c)
	}

	// A masked secret sent back keeps the stored one; other fields change.
	ok := h.command(d.id, fleetapi.CmdSetSection, fleetapi.SetSectionArgs{Section: "display", Values: map[string]any{"hostname": "chapel", "rotation": "90", "api_key": fleetapi.Masked}})
	if ok.State != "done" {
		t.Fatalf("set_section: %+v", ok)
	}
	got := d.display.stored()
	if got["hostname"] != "chapel" || got["rotation"] != "90" || got["api_key"] != "topsecret" {
		t.Fatalf("device values: %v", got)
	}
	// An empty secret keeps it too; a new one replaces it.
	h.command(d.id, fleetapi.CmdSetSection, fleetapi.SetSectionArgs{Section: "display", Values: map[string]any{"hostname": "chapel", "api_key": ""}})
	if got := d.display.stored(); got["api_key"] != "topsecret" {
		t.Fatalf("empty secret overwrote: %v", got)
	}
	h.command(d.id, fleetapi.CmdSetSection, fleetapi.SetSectionArgs{Section: "display", Values: map[string]any{"hostname": "chapel", "api_key": "newkey"}})
	if got := d.display.stored(); got["api_key"] != "newkey" {
		t.Fatalf("new secret not set: %v", got)
	}

	// The changed settings are re-reported (hash differs), still masked.
	waitFor(t, func() bool {
		h.do("GET", "/api/v1/devices/"+d.id+"/schema", h.admin, nil, 200, &rep)
		secs = rep.Sections
		return len(secs) == 1 && secs[0].Values["hostname"] == "chapel"
	})
	var hash2 string
	h.srv.db.QueryRow(`SELECT schema_hash FROM devices WHERE id=?`, d.id).Scan(&hash2)
	if hash2 == hash || secs[0].Values["api_key"] != fleetapi.Masked {
		t.Fatalf("re-report: hash %q -> %q, values %v", hash, hash2, secs[0].Values)
	}
}

func TestPreviewAuth(t *testing.T) {
	h := newHarness(t)
	d := h.startDevice(t)

	// No preview yet.
	h.do("GET", "/api/v1/devices/"+d.id+"/preview", h.admin, nil, 404, nil)
	if c := h.command(d.id, fleetapi.CmdPreview, nil); c.State != "done" {
		t.Fatalf("preview command: %+v", c)
	}
	req, _ := http.NewRequest("GET", h.ts.URL+"/api/v1/devices/"+d.id+"/preview", nil)
	req.Header.Set("Authorization", "Bearer "+h.admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || !bytes.Equal(b, tinyPNG()) {
		t.Fatalf("preview: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	// Not for anyone else: no admin, a device key, or the UI without a session.
	h.do("GET", "/api/v1/devices/"+d.id+"/preview", "", nil, 401, nil)
	var er fleetapi.EnrollResponse
	h.do("POST", "/api/v1/enroll", "", fleetapi.EnrollRequest{Token: h.token(false), Hostname: "other"}, 200, &er)
	h.do("GET", "/api/v1/devices/"+d.id+"/preview", er.APIKey, nil, 401, nil)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ = noRedirect.Get(h.ts.URL + "/ui/devices/" + d.id + "/preview")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("ui preview without session: %d", resp.StatusCode)
	}

	// Uploads need a device key, and must be an image.
	put := func(key string, body []byte) int {
		req, _ := http.NewRequest("PUT", h.ts.URL+"/api/v1/device/preview", bytes.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := put("", tinyPNG()); c != 401 {
		t.Fatalf("anonymous upload: %d", c)
	}
	if c := put(h.admin, tinyPNG()); c != 401 {
		t.Fatalf("admin-token upload: %d", c)
	}
	if c := put(er.APIKey, []byte("<html>not an image</html>")); c != http.StatusUnsupportedMediaType {
		t.Fatalf("html upload: %d", c)
	}
	if c := put(er.APIKey, tinyPNG()); c != 204 {
		t.Fatalf("device upload: %d", c)
	}
	// A device's upload lands on its own preview only.
	h.do("GET", "/api/v1/devices/"+er.DeviceID+"/preview", h.admin, nil, 200, nil)
}

// An old device (no command support) still works: heartbeats and config,
// and commands queue then expire with a clear message.
func TestOldDeviceCommandsExpire(t *testing.T) {
	h := newHarness(t)
	er := h.enroll(h.token(false))
	var hb fleetapi.HeartbeatResponse
	h.do("POST", "/api/v1/device/heartbeat", er.APIKey, fleetapi.Heartbeat{Status: fleetapi.Status{Hostname: "nuc", Version: "1.0"}}, 200, &hb)
	if len(hb.Features) == 0 {
		t.Fatalf("features not advertised: %+v", hb)
	}
	var c commandInfo
	h.do("POST", "/api/v1/devices/"+er.DeviceID+"/commands?wait=200ms", h.admin, map[string]any{"type": "restart"}, 201, &c)
	if c.State != "queued" {
		t.Fatalf("state: %+v", c)
	}
	now := time.Now()
	h.srv.now = func() time.Time { return now.Add(3 * time.Minute) }
	h.do("GET", fmt.Sprintf("/api/v1/devices/%s/commands/%d", er.DeviceID, c.ID), h.admin, nil, 200, &c)
	if c.State != "expired" || c.Message == "" {
		t.Fatalf("not expired: %+v", c)
	}
}

func TestMigrateOldDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "o.db")
	// A database as the previous release created it.
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if _, err := db.Exec(`INSERT INTO devices(id,key_hash,groups_json,config_json,status_json,last_seen,enrolled_at) VALUES('dev_1',?,'["lobby"]','{}','{"hostname":"nuc","version":"0.8"}',?,?)`,
		hashSecret("rnd_key"), now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO admin_tokens(hash,created_at,expires_at) VALUES(?,?,?)`, hashSecret("tok"), now, now+3600); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := New(Options{DBPath: path, ContentDir: filepath.Join(dir, "c"), AdminPassword: "pw", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var v int
	s.db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != len(migrations) {
		t.Fatalf("user_version = %d", v)
	}
	d, err := s.loadDevice(context.Background(), "dev_1")
	if err != nil || d.Hostname != "nuc" || d.Groups[0] != "lobby" {
		t.Fatalf("device after migration: %+v %v", d, err)
	}
	// The old device key and admin session still work.
	if _, ok := s.deviceFromKey(context.Background(), "rnd_key"); !ok {
		t.Fatal("device key lost")
	}
	req, _ := http.NewRequest("GET", "/api/v1/devices", nil)
	req.Header.Set("Authorization", "Bearer tok")
	if !s.isAdmin(req) {
		t.Fatal("admin session lost")
	}
	// Opening again is a no-op.
	s.Close()
	s2, err := New(Options{DBPath: path, ContentDir: filepath.Join(dir, "c"), AdminPassword: "pw", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	s2.Close()
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}
