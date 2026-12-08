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
	nets     []IPv4Config
}

func (f *fakeApplier) ApplyIdentity(context.Context) error {
	f.mu.Lock()
	f.identity++
	f.mu.Unlock()
	return nil
}
func (f *fakeApplier) SetIPv4(_ context.Context, c IPv4Config) error {
	f.mu.Lock()
	f.nets = append(f.nets, c)
	f.mu.Unlock()
	return nil
}
func (f *fakeApplier) identities() int { f.mu.Lock(); defer f.mu.Unlock(); return f.identity }
func (f *fakeApplier) netCount() int   { f.mu.Lock(); defer f.mu.Unlock(); return len(f.nets) }
func (f *fakeApplier) lastNet() IPv4Config {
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
		{IPv4: "dhcp"},
		{Name: "room-1", Timezone: "America/Chicago", IPv4: "static", Address: "192.168.1.50/24", Gateway: "192.168.1.1", DNS: "1.1.1.1, 8.8.8.8"},
	}
	for _, v := range ok {
		if err := v.Validate(); err != nil {
			t.Errorf("%+v: %v", v, err)
		}
	}
	bad := map[string]Settings{
		"zone":       {IPv4: "dhcp", Timezone: "Mars/Olympus"},
		"traversal":  {IPv4: "dhcp", Timezone: "../../etc/passwd"},
		"no prefix":  {IPv4: "static", Address: "192.168.1.50"},
		"network":    {IPv4: "static", Address: "192.168.1.0/24"},
		"off-net gw": {IPv4: "static", Address: "192.168.1.50/24", Gateway: "10.0.0.1"},
		"dns":        {IPv4: "static", Address: "192.168.1.50/24", DNS: "dns.example"},
		"mode":       {IPv4: "bootp"},
	}
	for name, v := range bad {
		if err := v.Validate(); err == nil {
			t.Errorf("%s: want error", name)
		}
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
	oldC, oldD := ConfirmWithin, ApplyDelay
	t.Cleanup(func() { ConfirmWithin, ApplyDelay = oldC, oldD })
	ApplyDelay = 0
	ConfirmWithin = time.Hour
	ap := &fakeApplier{}
	s := New(t.TempDir(), ap, nil)
	s.MarkLoaded()
	static := `{"ipv4":"static","address":"192.168.1.50/24","gateway":"192.168.1.1","dns":"1.1.1.1"}`
	if err := s.Set(json.RawMessage(static)); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return ap.netCount() == 1 })
	if c := ap.lastNet(); c.Method != "manual" || c.Address != "192.168.1.50/24" || c.Gateway != "192.168.1.1" || strings.Join(c.DNS, ",") != "1.1.1.1" {
		t.Fatalf("%+v", c)
	}
	if s.Status().(Status).PendingUntil == nil {
		t.Fatal("should wait for confirmation")
	}
	if !s.Confirm() || s.Status().(Status).PendingUntil != nil {
		t.Fatal("confirm")
	}

	// Not confirmed: the previous (fixed) settings come back.
	ConfirmWithin = 50 * time.Millisecond
	var reverted Settings
	done := make(chan struct{})
	s.OnRevert = func(v Settings) { reverted = v; close(done) }
	if err := s.Set(json.RawMessage(`{"ipv4":"dhcp"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("no revert")
	}
	eventually(t, func() bool { return ap.netCount() == 3 })
	if ap.lastNet().Address != "192.168.1.50/24" || reverted.IPv4 != "static" || s.Get().(Settings).IPv4 != "static" {
		t.Fatalf("%+v %+v", ap.lastNet(), reverted)
	}
}

func TestNoApplier(t *testing.T) {
	s := New(t.TempDir(), nil, nil)
	s.MarkLoaded()
	if err := s.Set(json.RawMessage(`{"ipv4":"dhcp","timezone":"Asia/Tokyo"}`)); err != nil {
		t.Fatal(err)
	}
	err := s.Set(json.RawMessage(`{"ipv4":"static","address":"10.0.0.5/8","timezone":"Asia/Tokyo"}`))
	if err == nil || s.Get().(Settings).IPv4 != "dhcp" || s.Get().(Settings).Timezone != "Asia/Tokyo" {
		t.Fatal(err, s.Get())
	}
}
