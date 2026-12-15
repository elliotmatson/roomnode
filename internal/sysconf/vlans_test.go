package sysconf

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseVLANs(t *testing.T) {
	for in, want := range map[string]string{"": "", "20": "20", " 30, 20 ;20 ": "20 30", "4094": "4094"} {
		ids, err := ParseVLANs(in)
		if err != nil || vlanText(ids) != want {
			t.Errorf("%q: %v %v", in, ids, err)
		}
	}
	for _, in := range []string{"0", "4095", "-1", "x", "20.30", "1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17"} {
		if _, err := ParseVLANs(in); err == nil {
			t.Errorf("%q: want error", in)
		}
	}
}

func TestVLANNames(t *testing.T) {
	withPorts(t)
	for _, k := range []string{"eno1", "eno1.020", "eno1.0", "eno1.x", "eno1.20.30", "lo.20", ".20", "a b.20"} {
		if _, _, ok := SplitVLAN(k); ok {
			t.Errorf("%q taken for a VLAN", k)
		}
	}
	if d := VLANDevice("enx00e04c6800b4", 4094); len(d) != 15 || d != "e04c6800b4.4094" {
		t.Errorf("long name: %q", d)
	}
	for dev, want := range map[string]string{"eno1.20": "eno1", "eno1": "", "wlan0.20": "", "eth7.20": "", "eno1.x": ""} {
		if got := VLANParent(dev); got != want {
			t.Errorf("VLANParent(%q) = %q, want %q", dev, got, want)
		}
	}
}

func set(t *testing.T, s *Section, js string) Settings {
	t.Helper()
	if err := s.Set(json.RawMessage(js)); err != nil {
		t.Fatal(err)
	}
	return s.Persist().(Settings)
}

// Listing a VLAN gives it settings and fields of its own; taking it off
// the list drops them, and the main port with it.
func TestVLANSettings(t *testing.T) {
	withPorts(t)
	s := New(t.TempDir(), &fakeApplier{}, nil)
	v := set(t, s, `{"main":"eno1.30","eno1.ipv4":"dhcp","eno1.vlans":"30, 20","eno1.20.name":" Audio ","eno1.20.ipv4":"static","eno1.20.address":"10.20.0.5/24"}`)
	if v.Main != "eno1.30" || v.Ports["eno1"].VLANs != "20 30" || v.Ports["eno1.20"].Name != "Audio" ||
		v.Ports["eno1.20"].Address != "10.20.0.5/24" || v.Ports["eno1.30"].IPv4 != "dhcp" {
		t.Fatalf("%+v", v)
	}
	var labels []string
	for _, p := range s.Ports() {
		labels = append(labels, p.Key+"="+p.Label)
	}
	if got := strings.Join(labels, ","); got != "eno1=Ethernet (eno1),eno1.20=Audio (VLAN 20, eno1),eno1.30=VLAN 30 (eno1),enp3s0=Ethernet (enp3s0),wlan0=Wi-Fi" {
		t.Fatal(got)
	}
	keys := map[string]bool{}
	for _, f := range s.Fields() {
		keys[f.Key] = true
	}
	if !keys["eno1.vlans"] || !keys["eno1.20.name"] || !keys["eno1.30.address"] || keys["eno1.20.vlans"] || keys["wlan0.vlans"] || keys["eno1.name"] {
		t.Fatalf("%v", keys)
	}

	// What's stored loads again.
	b, _ := json.Marshal(v)
	if again := set(t, New(t.TempDir(), nil, nil), string(b)); again.netKey() != v.netKey() || again.Ports["eno1.20"].Name != "Audio" {
		t.Fatalf("%s\n%+v", b, again)
	}

	b = []byte(strings.Replace(string(b), `"eno1.vlans":"20 30"`, `"eno1.vlans":"20"`, 1))
	v = set(t, s, string(b))
	if _, ok := v.Ports["eno1.30"]; ok || v.Main != "" || v.Ports["eno1.20"].Name != "Audio" {
		t.Fatalf("%+v", v)
	}
	for _, bad := range []string{`{"eno1.vlans":"5000"}`, `{"eno1.20.vlans":"30"}`, `{"eno1.name":"x"}`, `{"eno1.20.network":"x"}`,
		`{"eno1.x.ipv4":"dhcp"}`, `{"eno1.vlans":"20","eno1.20.name":"a\nb"}`, `{"eno1.vlans":"20","eno1.20.ipv4":"static"}`} {
		if err := s.Set(json.RawMessage(bad)); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
}

func TestVLANApply(t *testing.T) {
	withPorts(t)
	defer func(d time.Duration) { ApplyDelay = d }(ApplyDelay)
	ApplyDelay = 0
	ap := &fakeApplier{}
	s := New(t.TempDir(), ap, nil)
	set(t, s, `{"eno1.ipv4":"dhcp"}`)
	s.MarkLoaded()
	step := func(js string, want ...PortConfig) {
		t.Helper()
		ap.mu.Lock()
		ap.nets = nil
		ap.mu.Unlock()
		set(t, s, js)
		eventually(t, func() bool { return ap.netCount() >= len(want) })
		s.netMu.Lock() // until the apply is done
		s.netMu.Unlock()
		s.Confirm()
		ap.mu.Lock()
		defer ap.mu.Unlock()
		if len(ap.nets) != len(want) {
			t.Fatalf("got %+v", ap.nets)
		}
		for i, w := range want {
			if ap.nets[i].key() != w.key() {
				t.Fatalf("step %d: got %+v want %+v", i, ap.nets[i], w)
			}
		}
	}
	auto, off := IPv4Config{Method: "auto"}, IPv4Config{Method: "disabled"}
	vlan := func(id int, nodef bool) PortConfig {
		return PortConfig{Device: VLANDevice("eno1", id), Parent: "eno1", VLAN: id, IPv4: auto, NoDefault: nodef}
	}
	// Adding VLANs leaves the port itself alone.
	step(`{"eno1.ipv4":"dhcp","eno1.vlans":"20 30"}`, vlan(20, true), vlan(30, true))
	// The main port takes the internet traffic.
	main := vlan(30, false)
	main.Metric = MainMetric
	step(`{"eno1.ipv4":"dhcp","eno1.vlans":"20 30","main":"eno1.30"}`, main)
	// Turned off, the port stays up for its VLANs, which come back after it
	// and are the only way out.
	step(`{"eno1.ipv4":"off","eno1.vlans":"20 30"}`, PortConfig{Device: "eno1", IPv4: off, Trunk: true}, vlan(20, false), vlan(30, false))
	// Removing one comes first; the port is then set again.
	step(`{"eno1.ipv4":"off","eno1.vlans":"20"}`, PortConfig{Device: "eno1.30", Parent: "eno1", VLAN: 30, Remove: true})

	// A name is only a label: nothing to apply or confirm.
	set(t, s, `{"eno1.ipv4":"off","eno1.vlans":"20","eno1.20.name":"Audio"}`)
	if _, pending := s.Pending(); pending {
		t.Fatal("renaming a VLAN waits to be confirmed")
	}
}

// Unconfirmed VLANs are removed again.
func TestVLANRevert(t *testing.T) {
	withPorts(t)
	defer func(d, c time.Duration) { ApplyDelay, ConfirmWithin = d, c }(ApplyDelay, ConfirmWithin)
	ApplyDelay, ConfirmWithin = 0, 100*time.Millisecond
	ap := &fakeApplier{}
	s := New(t.TempDir(), ap, nil)
	set(t, s, `{"eno1.ipv4":"dhcp"}`)
	s.MarkLoaded()
	set(t, s, `{"eno1.ipv4":"dhcp","eno1.vlans":"20"}`)
	eventually(t, func() bool { return ap.netCount() == 2 })
	if c := ap.lastNet(); !c.Remove || c.Device != "eno1.20" {
		t.Fatalf("%+v", c)
	}
	if len(s.Ports()) != 3 {
		t.Fatalf("%+v", s.Ports())
	}
}

// A change that failed (no DHCP server) is undone too: the port gets its
// old address again and the VLAN goes.
func TestRevertAfterFailure(t *testing.T) {
	withPorts(t)
	defer func(d, c time.Duration) { ApplyDelay, ConfirmWithin = d, c }(ApplyDelay, ConfirmWithin)
	ApplyDelay, ConfirmWithin = 0, 100*time.Millisecond
	ap := &fakeApplier{fail: func(c PortConfig) error {
		if c.IPv4.Method == "auto" {
			return errors.New("no DHCP answer")
		}
		return nil
	}}
	s := New(t.TempDir(), ap, nil)
	set(t, s, `{"eno1.ipv4":"static","eno1.address":"192.168.1.50/24"}`)
	s.MarkLoaded()
	set(t, s, `{"eno1.ipv4":"dhcp","eno1.vlans":"20"}`)
	eventually(t, func() bool { return ap.netCount() == 4 })
	ap.mu.Lock()
	defer ap.mu.Unlock()
	if rm, old := ap.nets[2], ap.nets[3]; !rm.Remove || rm.Device != "eno1.20" || old.Device != "eno1" || old.IPv4.Address != "192.168.1.50/24" {
		t.Fatalf("%+v", ap.nets)
	}
}
