package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/sysconf"
)

type fakeApplier struct{ identity, ipv4 int }

func (f *fakeApplier) ApplyIdentity(context.Context) error               { f.identity++; return nil }
func (f *fakeApplier) SetPort(context.Context, sysconf.PortConfig) error { f.ipv4++; return nil }
func (f *fakeApplier) ScanWiFi(context.Context, string) ([]sysconf.WiFiNetwork, error) {
	return nil, nil
}
func (f *fakeApplier) SetWiFiCountry(context.Context, string) error { return nil }

func withSystem(sec **sysconf.Section) func(*env, *Options) {
	return func(e *env, o *Options) {
		s := sysconf.New(e.t.TempDir(), &fakeApplier{}, nil)
		if err := e.store.Register(s); err != nil {
			e.t.Fatal(err)
		}
		s.MarkLoaded()
		o.NetworkPending, o.ConfirmNetwork = s.Pending, s.Confirm
		o.Zones = []string{"America/Chicago", "Europe/London"}
		*sec = s
	}
}

func TestSetupSavesNameAndZone(t *testing.T) {
	var sec *sysconf.Section
	e := newEnv(t, withSystem(&sec))
	_, body := e.do("GET", "/setup", nil, nil)
	if !strings.Contains(body, `name="name"`) || !strings.Contains(body, "America/Chicago") {
		t.Fatal("setup should ask for a name and time zone")
	}
	resp, _ := e.postForm("/setup", url.Values{"code": {e.auth.SetupCode()}, "password": {"supersecret"},
		"confirm": {"supersecret"}, "name": {"Chapel"}, "timezone": {"America/Chicago"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("setup: %d", resp.StatusCode)
	}
	b, _ := json.Marshal(sec.Get())
	var got sysconf.Settings
	json.Unmarshal(b, &got)
	if got.Name != "chapel" || got.Timezone != "America/Chicago" {
		t.Fatalf("saved %+v", got)
	}
}

func TestDevicePageHasSystemSettings(t *testing.T) {
	old := sysconf.PortList
	sysconf.PortList = func() []sysconf.PortInfo {
		return []sysconf.PortInfo{{Name: "eno1", Label: "Ethernet (eno1)"}, {Name: "enp3s0", Label: "Ethernet (enp3s0)"}, {Name: "wlan0", WiFi: true, Label: "Wi-Fi"}}
	}
	t.Cleanup(func() { sysconf.PortList = old })
	var sec *sysconf.Section
	e := newEnv(t, withSystem(&sec))
	csrf := e.setupAndLogin()
	for page, wants := range map[string][]string{
		"/system":         {"Name and time zone", `name="timezone"`},
		"/system/network": {"Connections", `name="main"`, "<h2>Ethernet (enp3s0)</h2>", `name="eno1.address"`, "<h2>Wi-Fi</h2>", `name="wlan0.network"`, `name="country"`},
	} {
		_, body := e.do("GET", page, nil, nil)
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %q", page, want)
			}
		}
	}
	_, body := e.do("GET", "/", nil, nil)
	if strings.Contains(body, `/settings/system`) {
		t.Error("system should not be listed as a service")
	}

	// Saving one port's block changes that port only.
	resp, body := e.postForm("/system/network", url.Values{"csrf_token": {csrf}, "section": {"system"}, "group": {sysconf.PortGroup("enp3s0")},
		"enp3s0.ipv4": {"static"}, "enp3s0.address": {"10.9.0.5/24"}, "enp3s0.gateway": {""}, "enp3s0.dns": {""}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save: %d %s", resp.StatusCode, body)
	}
	v := sec.Persist().(sysconf.Settings)
	if p := v.Ports["enp3s0"]; p.IPv4 != "static" || p.Address != "10.9.0.5/24" || v.Ports["eno1"].IPv4 == "static" {
		t.Fatalf("%+v", v)
	}

	// A VLAN listed on a port gets a block of its own.
	resp, body = e.postForm("/system/network", url.Values{"csrf_token": {csrf}, "section": {"system"}, "group": {sysconf.PortGroup("eno1")},
		"eno1.ipv4": {"dhcp"}, "eno1.vlans": {"20"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save: %d %s", resp.StatusCode, body)
	}
	resp, body = e.postForm("/system/network", url.Values{"csrf_token": {csrf}, "section": {"system"}, "group": {sysconf.PortGroup("eno1.20")},
		"eno1.20.name": {"Audio"}, "eno1.20.ipv4": {"static"}, "eno1.20.address": {"10.20.0.5/24"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save VLAN: %d %s", resp.StatusCode, body)
	}
	_, body = e.do("GET", "/system/network", nil, nil)
	for _, want := range []string{"<h2>Audio (VLAN 20, eno1)</h2>", `name="eno1.20.address"`, `value="10.20.0.5/24"`, `value="eno1.20"`} {
		if !strings.Contains(body, want) {
			t.Errorf("network page lacks %q", want)
		}
	}
	if v := sec.Persist().(sysconf.Settings); v.Ports["eno1.20"].Address != "10.20.0.5/24" || v.Ports["enp3s0"].Address != "10.9.0.5/24" {
		t.Fatalf("%+v", v)
	}
}
