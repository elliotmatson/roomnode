package addons

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/sysconf"
)

func TestHelperSystemOps(t *testing.T) {
	h, svc, run, mem := newTestHelper(t)
	c := HelperClient{Socket: startHelper(t, h)}
	ctx := context.Background()

	if err := c.ApplyIdentity(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(run.Calls, "\n"), SetHostnameScript) || !strings.Contains(strings.Join(svc.Calls, "\n"), "restart avahi-daemon.service") {
		t.Fatalf("%v %v", run.Calls, svc.Calls)
	}

	// Ports: eno1 has a cable, enp3s0 doesn't, wlan0 is Wi-Fi.
	oldSys := SysNet
	SysNet = t.TempDir()
	t.Cleanup(func() { SysNet = oldSys })
	for dev, carrier := range map[string]string{"eno1": "1", "enp3s0": "0", "wlan0": "1"} {
		os.MkdirAll(filepath.Join(SysNet, dev, "device"), 0o755)
		os.WriteFile(filepath.Join(SysNet, dev, "carrier"), []byte(carrier+"\n"), 0o644)
	}

	const uuid = "0f8a3c1e-2b4d-4e6f-8a9b-0c1d2e3f4a5b"
	run.Out["nmcli -t -f UUID,TYPE,DEVICE connection show --active"] = "11111111-2222-3333-4444-555555555555:loopback:lo\n" + uuid + ":802-3-ethernet:eno1\n"
	run.Calls = nil
	err := c.SetPort(ctx, sysconf.PortConfig{Device: "eno1", Metric: 50,
		IPv4: sysconf.IPv4Config{Method: "manual", Address: "192.168.1.50/24", Gateway: "192.168.1.1", DNS: []string{"1.1.1.1", "8.8.8.8"}}})
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Join(run.Calls, "\n")
	for _, want := range []string{
		"nmcli connection modify " + uuid + " connection.autoconnect yes ipv4.method manual ipv4.addresses 192.168.1.50/24 ipv4.gateway 192.168.1.1 ipv4.dns 1.1.1.1 8.8.8.8 ipv4.ignore-auto-dns yes ipv4.route-metric 50",
		"nmcli --wait 20 connection up " + uuid,
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing %q in\n%s", want, calls)
		}
	}

	// A port with no connection gets roomnode's own; without a cable it
	// isn't brought up.
	run.Calls = nil
	if err := c.SetPort(ctx, sysconf.PortConfig{Device: "enp3s0", IPv4: sysconf.IPv4Config{Method: "auto"}}); err != nil {
		t.Fatal(err)
	}
	calls = strings.Join(run.Calls, "\n")
	pu := portUUID("enp3s0")
	if !strings.Contains(calls, "nmcli connection add type ethernet ifname enp3s0 con-name roomnode-enp3s0 connection.uuid "+pu) ||
		!strings.Contains(calls, "ipv4.method auto ipv4.addresses  ipv4.gateway  ipv4.dns  ipv4.ignore-auto-dns no ipv4.route-metric -1") ||
		strings.Contains(calls, "connection up") {
		t.Fatal(calls)
	}
	run.Calls = nil
	if err := c.SetPort(ctx, sysconf.PortConfig{Device: "eno1", IPv4: sysconf.IPv4Config{Method: "disabled"}}); err != nil {
		t.Fatal(err)
	}
	if calls = strings.Join(run.Calls, "\n"); !strings.Contains(calls, "connection.autoconnect no") || !strings.Contains(calls, "connection down "+uuid) {
		t.Fatal(calls)
	}

	// Wi-Fi is a keyfile: the password isn't on a command line.
	run.Calls = nil
	err = c.SetPort(ctx, sysconf.PortConfig{Device: "wlan0", WiFi: true, IPv4: sysconf.IPv4Config{Method: "auto"},
		SSID: ` Café\Net`, Password: "pa ss\\word", KeyMgmt: "sae", Hidden: true})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(NMDir, "roomnode-wifi-wlan0.nmconnection")
	kf := string(mem.Files[path])
	for _, want := range []string{"type=wifi\ninterface-name=wlan0\nautoconnect=true", `ssid=\sCafé\\Net`, "hidden=true", "key-mgmt=sae\npsk=pa ss\\\\word", "[ipv4]\nmethod=auto"} {
		if !strings.Contains(kf, want) {
			t.Errorf("keyfile missing %q:\n%s", want, kf)
		}
	}
	if mem.Modes[path] != 0o600 {
		t.Errorf("mode %v", mem.Modes[path])
	}
	calls = strings.Join(run.Calls, "\n")
	if !strings.Contains(calls, "nmcli connection load "+path) || !strings.Contains(calls, "nmcli --wait 30 connection up "+portUUID("wifi:wlan0")) || strings.Contains(calls, "word") {
		t.Fatal(calls)
	}

	run.Out["nmcli -t -f IN-USE,SSID,SIGNAL,SECURITY device wifi list ifname wlan0 --rescan auto"] = "*:Staff:70:WPA2\n :Staff:85:WPA2\n :Odd\\:Name:30:\n :::\n"
	nets, err := c.ScanWiFi(ctx, "wlan0")
	if err != nil || len(nets) != 2 || nets[0].SSID != "Staff" || nets[0].Signal != 85 || !nets[0].InUse || nets[1].SSID != "Odd:Name" {
		t.Fatalf("%+v %v", nets, err)
	}
	run.Calls = nil
	if err := c.SetWiFiCountry(ctx, "GB"); err != nil || strings.Join(run.Calls, "\n") != "iw reg set GB" {
		t.Fatal(err, run.Calls)
	}

	// Anything odd is refused before nmcli runs.
	ip := func(c sysconf.IPv4Config) sysconf.PortConfig { return sysconf.PortConfig{Device: "eno1", IPv4: c} }
	for _, bad := range []sysconf.PortConfig{
		ip(sysconf.IPv4Config{Method: "manual", Address: "192.168.1.50/24 ipv4.method disabled"}),
		ip(sysconf.IPv4Config{Method: "manual", Address: "192.168.1.50/24", DNS: []string{"1.1.1.1 +ipv6"}}),
		ip(sysconf.IPv4Config{Method: "shared"}),
		ip(sysconf.IPv4Config{Method: "auto", Address: "10.0.0.1/8"}),
		{Device: "eth9", IPv4: sysconf.IPv4Config{Method: "auto"}},
		{Device: "../x", IPv4: sysconf.IPv4Config{Method: "auto"}},
		{Device: "eno1", IPv4: sysconf.IPv4Config{Method: "auto"}, SSID: "x"},
		{Device: "wlan0", WiFi: true, IPv4: sysconf.IPv4Config{Method: "auto"}, SSID: "x\ny"},
		{Device: "wlan0", WiFi: true, IPv4: sysconf.IPv4Config{Method: "auto"}, SSID: "x", Password: "12345678", KeyMgmt: "wep"},
		{Device: "wlan0", WiFi: true, IPv4: sysconf.IPv4Config{Method: "auto"}, SSID: "x", Password: "12345678", KeyMgmt: "none"},
	} {
		run.Calls = nil
		if err := c.SetPort(ctx, bad); err == nil || len(run.Calls) != 0 {
			t.Errorf("%+v accepted (%v)", bad, run.Calls)
		}
	}
	for _, bad := range []string{"USA", "g b", "-x"} {
		run.Calls = nil
		if err := c.SetWiFiCountry(ctx, bad); err == nil || len(run.Calls) != 0 {
			t.Errorf("country %q accepted", bad)
		}
	}
}

func TestHelperVLAN(t *testing.T) {
	h, _, run, mem := newTestHelper(t)
	c := HelperClient{Socket: startHelper(t, h)}
	ctx := context.Background()
	oldSys := SysNet
	SysNet = t.TempDir()
	t.Cleanup(func() { SysNet = oldSys })
	for _, d := range []string{"eno1/device", "wlan0/device", "wlan0/wireless"} {
		os.MkdirAll(filepath.Join(SysNet, d), 0o755)
	}
	os.WriteFile(filepath.Join(SysNet, "eno1/carrier"), []byte("1\n"), 0o644)

	auto := sysconf.IPv4Config{Method: "auto"}
	vlan := sysconf.PortConfig{Device: "eno1.20", Parent: "eno1", VLAN: 20, IPv4: auto, NoDefault: true}
	if err := c.SetPort(ctx, vlan); err != nil {
		t.Fatal(err)
	}
	path, uuid := filepath.Join(NMDir, "roomnode-eno1.20.nmconnection"), portUUID("vlan:eno1.20")
	kf := string(mem.Files[path])
	for _, want := range []string{"type=vlan\ninterface-name=eno1.20\nautoconnect=true", "[vlan]\nflags=1\nid=20\nparent=eno1\n",
		"[ipv4]\nmethod=auto\nnever-default=true\nignore-auto-dns=true\n", "[ipv6]\nmethod=auto\nnever-default=true\n"} {
		if !strings.Contains(kf, want) {
			t.Errorf("keyfile missing %q:\n%s", want, kf)
		}
	}
	if calls := strings.Join(run.Calls, "\n"); calls != "nmcli connection load "+path+"\nnmcli --wait 20 connection up "+uuid {
		t.Fatal(calls)
	}

	// Removing it deletes the connection, if it's there.
	rm := sysconf.PortConfig{Device: "eno1.20", Parent: "eno1", VLAN: 20, Remove: true}
	run.Calls = nil
	if err := c.SetPort(ctx, rm); err != nil || strings.Contains(strings.Join(run.Calls, "\n"), "delete") {
		t.Fatal(err, run.Calls)
	}
	run.Out["nmcli -t -f UUID connection show"] = "11111111-2222-3333-4444-555555555555\n" + uuid + "\n"
	if err := c.SetPort(ctx, rm); err != nil || !strings.Contains(strings.Join(run.Calls, "\n"), "nmcli connection delete "+uuid) {
		t.Fatal(err, run.Calls)
	}

	// A port that's off stays up, without addresses, for its VLANs.
	run.Calls = nil
	if err := c.SetPort(ctx, sysconf.PortConfig{Device: "eno1", IPv4: sysconf.IPv4Config{Method: "disabled"}, Trunk: true}); err != nil {
		t.Fatal(err)
	}
	if calls := strings.Join(run.Calls, "\n"); !strings.Contains(calls, "connection.autoconnect yes ipv4.method disabled") ||
		!strings.Contains(calls, "ipv6.method disabled") || !strings.Contains(calls, "connection up") {
		t.Fatal(calls)
	}

	for _, bad := range []sysconf.PortConfig{
		{Device: "eno1.21", Parent: "eno1", VLAN: 20, IPv4: auto},
		{Device: "eno1.0", Parent: "eno1", IPv4: auto},
		{Device: "eno1.5000", Parent: "eno1", VLAN: 5000, IPv4: auto},
		{Device: "eth9.20", Parent: "eth9", VLAN: 20, IPv4: auto},
		{Device: "wlan0.20", Parent: "wlan0", VLAN: 20, IPv4: auto},
		{Device: "../x.20", Parent: "../x", VLAN: 20, Remove: true},
		{Device: "eno1", IPv4: auto, Remove: true},
		{Device: "eno1", IPv4: auto, Trunk: true},
	} {
		if err := c.SetPort(ctx, bad); err == nil {
			t.Errorf("%+v: want error", bad)
		}
	}
}
