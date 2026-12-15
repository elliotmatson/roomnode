package sysconf

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeApplier struct {
	mu       sync.Mutex
	identity int
	nets     []PortConfig
	country  []string
	scan     []WiFiNetwork
	fail     func(PortConfig) error
}

func (f *fakeApplier) ApplyIdentity(context.Context) error {
	f.mu.Lock()
	f.identity++
	f.mu.Unlock()
	return nil
}
func (f *fakeApplier) SetPort(_ context.Context, c PortConfig) error {
	f.mu.Lock()
	f.nets = append(f.nets, c)
	f.mu.Unlock()
	if f.fail != nil {
		return f.fail(c)
	}
	return nil
}
func (f *fakeApplier) ScanWiFi(context.Context, string) ([]WiFiNetwork, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scan, nil
}
func (f *fakeApplier) SetWiFiCountry(_ context.Context, c string) error {
	f.mu.Lock()
	f.country = append(f.country, c)
	f.mu.Unlock()
	return nil
}

// withPorts makes PortList return a wired eno1 and enp3s0 and a Wi-Fi wlan0.
func withPorts(t *testing.T) {
	old := PortList
	PortList = func() []PortInfo {
		return labelPorts([]PortInfo{{Name: "wlan0", WiFi: true}, {Name: "enp3s0"}, {Name: "eno1"}})
	}
	t.Cleanup(func() { PortList = old })
}
func (f *fakeApplier) identities() int { f.mu.Lock(); defer f.mu.Unlock(); return f.identity }
func (f *fakeApplier) netCount() int   { f.mu.Lock(); defer f.mu.Unlock(); return len(f.nets) }
func (f *fakeApplier) lastNet() PortConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nets[len(f.nets)-1]
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("condition not met")
		}
	}
}

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{
		"Room 101": "room-101", " Green_Room ": "green-room", "a--b": "a-b", "Café!": "caf", "-x-": "x",
	} {
		if got := CleanName(in); got != want {
			t.Errorf("CleanName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidate(t *testing.T) {
	ok := []Settings{
		{},
		{Name: "room-1", Timezone: "America/Chicago", Main: "eno1", Country: "US", Ports: map[string]Port{
			"eno1":   {IPv4: "static", Address: "192.168.1.50/24", Gateway: "192.168.1.1", DNS: "1.1.1.1, 8.8.8.8"},
			"wlan0":  {IPv4: "dhcp", Network: "Café Wi-Fi", Password: "correct horse"},
			"enp3s0": {IPv4: "off"},
		}},
	}
	for _, v := range ok {
		if err := v.Validate(); err != nil {
			t.Errorf("%+v: %v", v, err)
		}
	}
	port := func(p Port) Settings { return Settings{Ports: map[string]Port{"eno1": p}} }
	bad := map[string]Settings{
		"zone":       {Timezone: "Mars/Olympus"},
		"traversal":  {Timezone: "../../etc/passwd"},
		"country":    {Country: "USA"},
		"main":       {Main: "eth0 up"},
		"no prefix":  port(Port{IPv4: "static", Address: "192.168.1.50"}),
		"network":    port(Port{IPv4: "static", Address: "192.168.1.0/24"}),
		"off-net gw": port(Port{IPv4: "static", Address: "192.168.1.50/24", Gateway: "10.0.0.1"}),
		"dns":        port(Port{IPv4: "static", Address: "192.168.1.50/24", DNS: "dns.example"}),
		"mode":       port(Port{IPv4: "bootp"}),
		"ssid":       port(Port{IPv4: "dhcp", Network: "a\nb"}),
		"long ssid":  port(Port{IPv4: "dhcp", Network: strings.Repeat("x", 33)}),
		"short pw":   port(Port{IPv4: "dhcp", Network: "x", Password: "1234567"}),
		"hex pw":     port(Port{IPv4: "dhcp", Network: "x", Password: strings.Repeat("g", 64)}),
	}
	for name, v := range bad {
		if err := v.Validate(); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

// The flat form round-trips, settings from before several ports move to
// the first wired port, and Get hides the Wi-Fi password.
func TestSettingsJSON(t *testing.T) {
	withPorts(t)
	s := New(t.TempDir(), &fakeApplier{}, nil)
	if err := s.Set(json.RawMessage(`{"ipv4":"static","address":"10.0.0.5/24","gateway":"10.0.0.1"}`)); err != nil {
		t.Fatal(err)
	}
	if p := s.Persist().(Settings).Ports["eno1"]; p.IPv4 != "static" || p.Address != "10.0.0.5/24" {
		t.Fatalf("legacy not moved to eno1: %+v", s.Persist())
	}
	in := `{"name":"","timezone":"","main":"wlan0","country":"gb","eno1.ipv4":"dhcp","wlan0.ipv4":"dhcp","wlan0.network":"+other","wlan0.other":"Back Office","wlan0.password":"secret-pass"}`
	if err := s.Set(json.RawMessage(in)); err != nil {
		t.Fatal(err)
	}
	v := s.Persist().(Settings)
	if w := v.Ports["wlan0"]; w.Network != "Back Office" || !w.Hidden || w.Password != "secret-pass" || v.Country != "GB" {
		t.Fatalf("%+v", v)
	}
	b, _ := json.Marshal(s.Get())
	var m map[string]any
	json.Unmarshal(b, &m)
	if m["wlan0.password"] != Redacted || m["wlan0.network"] != OtherNetwork || m["wlan0.other"] != "Back Office" || m["enp3s0.network"] != nil {
		t.Fatalf("get: %s", b)
	}
	// Sending the hidden password back keeps the stored one.
	if err := s.Set(b); err != nil {
		t.Fatal(err)
	}
	if s.Persist().(Settings).Ports["wlan0"].Password != "secret-pass" {
		t.Fatal("password lost")
	}
	if err := s.Set(json.RawMessage(`{"eno1.speed":"10"}`)); err == nil {
		t.Fatal("unknown key accepted")
	}
}

// Each port has its own block of fields; Wi-Fi lists what a scan found.
func TestPortFields(t *testing.T) {
	withPorts(t)
	ap := &fakeApplier{scan: []WiFiNetwork{{SSID: "Guest", Signal: 40}, {SSID: "Staff", Signal: 80, Security: "WPA2"}}}
	s := New(t.TempDir(), ap, nil)
	s.Fields()
	eventually(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.scans["wlan0"]) == 2 })
	groups := map[string][]string{}
	var network []string
	for _, f := range s.Fields() {
		groups[f.Group] = append(groups[f.Group], f.Key)
		if f.Key == "wlan0.network" {
			for _, c := range f.Choices {
				network = append(network, c.Label)
			}
		}
	}
	if strings.Join(groups["network"], ",") != "main" || len(groups[PortGroup("eno1")]) != 5 ||
		strings.Join(groups[PortGroup("wlan0")], ",") != "wlan0.network,wlan0.other,wlan0.password,country,wlan0.ipv4,wlan0.address,wlan0.gateway,wlan0.dns" {
		t.Fatalf("%v", groups)
	}
	if strings.Join(network, ",") != "Not connected,Staff,Guest (open),Other network…" {
		t.Fatalf("%v", network)
	}
	if l := PortList(); l[0].Label != "Ethernet (eno1)" || l[2].Label != "Wi-Fi" {
		t.Fatalf("%+v", l)
	}
}

func TestIdentityFiles(t *testing.T) {
	dir := t.TempDir()
	ap := &fakeApplier{}
	s := New(dir, ap, nil)
	var named atomic.Int32
	s.OnName = func() { named.Add(1) }
	if err := s.Set(json.RawMessage(`{"name":"Room 101","timezone":"Europe/London"}`)); err != nil {
		t.Fatal(err)
	}
	// Loading at start writes the files; the boot script already applied them.
	b, _ := os.ReadFile(filepath.Join(dir, "hostname"))
	z, _ := os.ReadFile(filepath.Join(dir, "timezone"))
	if string(b) != "room-101\n" || string(z) != "Europe/London\n" || ap.identities() != 0 {
		t.Fatalf("%q %q %d", b, z, ap.identities())
	}
	s.MarkLoaded()
	if err := s.Set(json.RawMessage(`{"name":"","timezone":"UTC"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hostname")); !os.IsNotExist(err) {
		t.Fatal("hostname file should be gone for the automatic name")
	}
	if _, err := os.Stat(filepath.Join(dir, "timezone")); !os.IsNotExist(err) {
		t.Fatal("timezone file should be gone for UTC")
	}
	eventually(t, func() bool { return named.Load() == 1 })
	if ap.identities() != 1 || ap.netCount() != 0 {
		t.Fatalf("identity %d nets %d", ap.identities(), ap.netCount())
	}
}

func TestNetworkConfirmAndRevert(t *testing.T) {
	withPorts(t)
	oldC, oldD := ConfirmWithin, ApplyDelay
	t.Cleanup(func() { ConfirmWithin, ApplyDelay = oldC, oldD })
	ApplyDelay = 0
	ConfirmWithin = time.Hour
	ap := &fakeApplier{}
	s := New(t.TempDir(), ap, nil)
	s.MarkLoaded()
	static := `{"eno1.ipv4":"static","eno1.address":"192.168.1.50/24","eno1.gateway":"192.168.1.1","eno1.dns":"1.1.1.1"}`
	if err := s.Set(json.RawMessage(static)); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return ap.netCount() == 1 })
	if c := ap.lastNet(); c.Device != "eno1" || c.IPv4.Method != "manual" || c.IPv4.Address != "192.168.1.50/24" || c.IPv4.Gateway != "192.168.1.1" || strings.Join(c.IPv4.DNS, ",") != "1.1.1.1" || c.Metric != 0 {
		t.Fatalf("%+v", c)
	}
	if s.Status().(Status).PendingUntil == nil {
		t.Fatal("should wait for confirmation")
	}
	if !s.Confirm() || s.Status().(Status).PendingUntil != nil {
		t.Fatal("confirm")
	}

	// Only what changed is applied: making Wi-Fi main sets wlan0 alone.
	ap.scan = nil
	if err := s.Set(json.RawMessage(static[:len(static)-1] + `,"main":"wlan0","wlan0.ipv4":"dhcp","wlan0.network":"Staff","wlan0.password":"secret-pass"}`)); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return ap.netCount() == 2 })
	if c := ap.lastNet(); c.Device != "wlan0" || !c.WiFi || c.SSID != "Staff" || c.KeyMgmt != "wpa-psk" || c.Metric != MainMetric {
		t.Fatalf("%+v", c)
	}
	s.Confirm()

	// Not confirmed: the previous settings come back.
	ConfirmWithin = 50 * time.Millisecond
	var reverted Settings
	done := make(chan struct{})
	s.OnRevert = func(v Settings) { reverted = v; close(done) }
	if err := s.Set(json.RawMessage(`{"eno1.ipv4":"dhcp","main":"wlan0","wlan0.network":"Staff","wlan0.password":"secret-pass"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("no revert")
	}
	eventually(t, func() bool { return ap.netCount() == 4 })
	if c := ap.lastNet(); c.Device != "eno1" || c.IPv4.Address != "192.168.1.50/24" || reverted.Ports["eno1"].IPv4 != "static" || s.Persist().(Settings).Ports["eno1"].IPv4 != "static" {
		t.Fatalf("%+v %+v", ap.lastNet(), reverted)
	}
}

// The Wi-Fi country is set at start (it doesn't survive a restart) and
// when it changes.
func TestWiFiCountry(t *testing.T) {
	withPorts(t)
	ap := &fakeApplier{}
	s := New(t.TempDir(), ap, nil)
	if err := s.Set(json.RawMessage(`{"country":"US"}`)); err != nil {
		t.Fatal(err)
	}
	s.MarkLoaded()
	if err := s.Set(json.RawMessage(`{"country":"CA"}`)); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { ap.mu.Lock(); defer ap.mu.Unlock(); return len(ap.country) == 2 })
	if ap.netCount() != 0 {
		t.Fatal("country change applied ports")
	}
}

func TestNoApplier(t *testing.T) {
	withPorts(t)
	s := New(t.TempDir(), nil, nil)
	s.MarkLoaded()
	if err := s.Set(json.RawMessage(`{"timezone":"Asia/Tokyo"}`)); err != nil {
		t.Fatal(err)
	}
	err := s.Set(json.RawMessage(`{"eno1.ipv4":"static","eno1.address":"10.0.0.5/8","timezone":"Asia/Tokyo"}`))
	if err == nil || len(s.Persist().(Settings).Ports) != 0 || s.Get().(Settings).Timezone != "Asia/Tokyo" {
		t.Fatal(err, s.Get())
	}
}

func pendingExists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, pendingFile))
	return err == nil
}

// Settings left unconfirmed when the daemon stops come back at the next
// start, and are saved.
func TestPendingSurvivesRestart(t *testing.T) {
	withPorts(t)
	oldC, oldD := ConfirmWithin, ApplyDelay
	t.Cleanup(func() { ConfirmWithin, ApplyDelay = oldC, oldD })
	ApplyDelay, ConfirmWithin = 0, time.Hour
	dir := t.TempDir()
	ap1 := &fakeApplier{}
	s := New(dir, ap1, nil)
	if err := s.Set(json.RawMessage(`{"eno1.ipv4":"static","eno1.address":"10.0.0.5/24"}`)); err != nil {
		t.Fatal(err)
	}
	s.MarkLoaded()
	if err := s.Set(json.RawMessage(`{"eno1.ipv4":"static","eno1.address":"10.9.9.9/24"}`)); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return ap1.netCount() == 1 })
	if !pendingExists(dir) {
		t.Fatal("no pending record")
	}
	stored, _ := json.Marshal(s.Persist())
	s.pending.Stop()

	// The restart: the stored (unconfirmed) settings load, then go back.
	ap := &fakeApplier{}
	s2 := New(dir, ap, nil)
	var saved atomic.Value
	s2.OnRevert = func(v Settings) { saved.Store(v) }
	if err := s2.Set(stored); err != nil {
		t.Fatal(err)
	}
	s2.MarkLoaded()
	if p := s2.Persist().(Settings).Ports["eno1"]; p.Address != "10.0.0.5/24" {
		t.Fatalf("not reverted: %+v", p)
	}
	eventually(t, func() bool { return saved.Load() != nil && !pendingExists(dir) })
	if c := ap.lastNet(); c.Device != "eno1" || c.IPv4.Address != "10.0.0.5/24" {
		t.Fatalf("%+v", c)
	}
	if saved.Load().(Settings).Ports["eno1"].Address != "10.0.0.5/24" {
		t.Fatal("reverted settings not saved")
	}
	if _, ok := s2.Pending(); ok {
		t.Fatal("still pending")
	}
}

func TestConfirmRemovesPending(t *testing.T) {
	withPorts(t)
	oldC, oldD := ConfirmWithin, ApplyDelay
	t.Cleanup(func() { ConfirmWithin, ApplyDelay = oldC, oldD })
	ApplyDelay, ConfirmWithin = 0, time.Hour
	dir := t.TempDir()
	ap1 := &fakeApplier{}
	s := New(dir, ap1, nil)
	s.MarkLoaded()
	if err := s.Set(json.RawMessage(`{"eno1.ipv4":"static","eno1.address":"10.0.0.5/24"}`)); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return ap1.netCount() == 1 })
	if !pendingExists(dir) {
		t.Fatal("no pending record")
	}
	if !s.Confirm() || pendingExists(dir) {
		t.Fatal("record kept after confirm")
	}
	// A restart now keeps the confirmed settings.
	stored, _ := json.Marshal(s.Persist())
	ap := &fakeApplier{}
	s2 := New(dir, ap, nil)
	s2.Set(stored)
	s2.MarkLoaded()
	time.Sleep(20 * time.Millisecond)
	if s2.Persist().(Settings).Ports["eno1"].Address != "10.0.0.5/24" || ap.netCount() != 0 {
		t.Fatalf("%+v %d", s2.Persist(), ap.netCount())
	}
}

// Two quick changes: only the later one is applied.
func TestQuickSetsApplyInOrder(t *testing.T) {
	withPorts(t)
	oldC, oldD := ConfirmWithin, ApplyDelay
	t.Cleanup(func() { ConfirmWithin, ApplyDelay = oldC, oldD })
	ApplyDelay, ConfirmWithin = 30*time.Millisecond, time.Hour
	ap := &fakeApplier{}
	s := New(t.TempDir(), ap, nil)
	s.MarkLoaded()
	for _, a := range []string{"10.0.0.5/24", "10.0.0.6/24"} {
		if err := s.Set(json.RawMessage(`{"eno1.ipv4":"static","eno1.address":"` + a + `"}`)); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, func() bool { return ap.netCount() >= 1 })
	time.Sleep(100 * time.Millisecond)
	if n := ap.netCount(); n != 1 || ap.lastNet().IPv4.Address != "10.0.0.6/24" {
		t.Fatalf("%d applies, last %+v", n, ap.lastNet())
	}
	s.Confirm()
}
