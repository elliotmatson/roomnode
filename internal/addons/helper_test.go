package addons

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// newTestHelper returns a prepared Helper over fakes with real (temp) base
// and unit directories, so symlink checks run against the disk.
func newTestHelper(t *testing.T) (*Helper, *FakeServices, *FakeRunner, *MemFS) {
	h, svc, run, mem, _ := newTestHelperInst(t)
	return h, svc, run, mem
}

func newTestHelperInst(t *testing.T) (*Helper, *FakeServices, *FakeRunner, *MemFS, *FakeInstaller) {
	t.Helper()
	tmp := t.TempDir()
	base, unit := filepath.Join(tmp, "addons"), filepath.Join(tmp, "unit")
	for _, d := range []string{base, unit} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	svc, run, mem, inst := NewFakeServices(), NewFakeRunner(), NewMemFS(), NewFakeInstaller()
	h := &Helper{
		BaseDir: base, UnitDir: unit, AllowUID: os.Getuid(),
		Services: svc, Run: run, FS: mem, Installer: inst,
	}
	if err := h.prepare(); err != nil {
		t.Fatal(err)
	}
	return h, svc, run, mem, inst
}

// startHelper serves h on a real unix socket in a short temp dir (macOS
// limits socket paths to 104 bytes).
func startHelper(t *testing.T, h *Helper) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "rnh")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "h.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		<-done
		os.RemoveAll(dir)
	})
	return sock
}

func TestHelperRunAllowlist(t *testing.T) {
	h, _, _, _ := newTestHelper(t)
	key := filepath.Join(h.BaseDir, "tailscale", "authkey")
	ok := [][]string{
		{"usbip", "bind", "-b", "1-1.2"},
		{"usbip", "unbind", "-b", "3-4"},
		{"usbip", "list", "-l"},
		{"usbip", "list", "-p", "-l"},
		{"usbip", "version"},
		{"tailscale", "version"},
		{"tailscale", "down"},
		{"tailscale", "status", "--json", "--peers=false"},
		{"tailscale", "up", "--reset", "--timeout=60s", "--accept-routes=false"},
		{"tailscale", "up", "--reset", "--timeout=5s", "--accept-routes=false", "--hostname=room1"},
		{"tailscale", "up", "--reset", "--timeout=60s", "--accept-routes=true", "--hostname=room1",
			"--advertise-tags=tag:roomnode,tag:av", "--login-server=https://hs.example.com", "--auth-key=file:" + key},
		{"tailscale", "up", "--reset", "--timeout=60s", "--accept-routes=false", "--advertise-routes=10.0.42.0/24,192.168.10.0/24", "--advertise-exit-node"},
		{"sysctl", "-w", "net.ipv4.ip_forward=1", "net.ipv6.conf.all.forwarding=1"},
		{"sysctl", "-w", "net.ipv4.ip_forward=0", "net.ipv6.conf.all.forwarding=0"},
		{"upsd", "-V"},
		{"ser2net", "-v"},
	}
	for _, c := range ok {
		if err := h.checkRun(c[0], c[1:]); err != nil {
			t.Errorf("%v rejected: %v", c, err)
		}
	}
	bad := [][]string{
		{"sh", "-c", "id"},
		{"/bin/sh"},
		{"systemctl", "start", "ssh.service"},
		{"/usr/sbin/usbip", "bind", "-b", "1-1"},
		{"usbip", "bind", "-b", "1-1;reboot"},
		{"usbip", "bind", "--busid=1-1"},
		{"usbip", "attach", "-r", "evil", "-b", "1-1"},
		{"usbip", "bind", "-b", "1-1", "extra"},
		{"tailscale", "up", "--auth-key=file:/etc/shadow"},
		{"tailscale", "up", "--auth-key=tskey-abc"},
		{"tailscale", "up", "--exit-node=100.1.1.1"},
		{"tailscale", "up", "--ssh"},
		{"tailscale", "up", "--timeout=0"},
		{"tailscale", "up", "--hostname=a b"},
		{"tailscale", "up", "--advertise-tags=roomnode"},
		{"tailscale", "up", "--login-server=file:///etc/passwd"},
		{"tailscale", "up", "--timeout=1h"},
		{"tailscale", "up", "--reset", "--reset"},
		{"tailscale", "up", "--advertise-routes=0.0.0.0/0"},
		{"tailscale", "up", "--advertise-routes=10.0.42.7/24"},
		{"tailscale", "up", "--advertise-routes=10.0.0.0/8;id"},
		{"tailscale", "up", "--advertise-exit-node=true"},
		{"sysctl", "-w", "kernel.modules_disabled=1"},
		{"sysctl", "-w", "net.ipv4.ip_forward=1"},
		{"tailscale", "set", "--ssh"},
		{"tailscale", "status"},
		{"tailscale", "version", "--daemon"},
		{"upsd", "-V", "-c", "stop"},
		{"ser2net", "-c", "/tmp/x.yaml"},
	}
	for _, c := range bad {
		if err := h.checkRun(c[0], c[1:]); err == nil {
			t.Errorf("%v accepted", c)
		}
	}
}

func TestHelperUnitAllowlist(t *testing.T) {
	h, svc, _, _ := newTestHelper(t)
	ctx := context.Background()
	for u := range managedUnits {
		for _, op := range []string{"enable", "disable", "start", "stop", "restart", "state"} {
			if r := h.handle(ctx, helperRequest{Op: op, Unit: u}); r.Err != "" {
				t.Errorf("%s %s: %s", op, u, r.Err)
			}
		}
	}
	if r := h.handle(ctx, helperRequest{Op: "daemon-reload"}); r.Err != "" {
		t.Errorf("daemon-reload: %s", r.Err)
	}
	svc.Reset()
	for _, u := range []string{"ssh.service", "getty@tty1.service", "roomnoded.service", "nut-driver@.service",
		"", "../../etc/x.service", "satellite.service extra", "-H evil", "reboot.target"} {
		for _, op := range []string{"enable", "start", "restart", "stop", "state"} {
			if r := h.handle(ctx, helperRequest{Op: op, Unit: u}); r.Err == "" {
				t.Errorf("%s %q accepted", op, u)
			}
		}
	}
	for _, op := range []string{"exec", "shell", "reboot", "write-any", ""} {
		if r := h.handle(ctx, helperRequest{Op: op, Name: "sh"}); r.Err == "" {
			t.Errorf("op %q accepted", op)
		}
	}
	if len(svc.Calls) != 0 {
		t.Errorf("rejected requests reached systemctl: %v", svc.Calls)
	}
}

func TestHelperFilePolicy(t *testing.T) {
	h, _, _, _ := newTestHelper(t)
	b, u := h.BaseDir, h.UnitDir
	type w struct {
		path  string
		data  string
		mode  fs.FileMode
		group string
	}
	companion := companionUnit(CompanionSettings{AdminPort: 8000, AdminAddress: "0.0.0.0"}, filepath.Join(b, "companion", "current"))
	companionLocal := companionUnit(CompanionSettings{AdminPort: 8123, AdminAddress: "127.0.0.1"}, filepath.Join(b, "companion", "current"))
	satellite := satelliteUnit(filepath.Join(b, "satellite"))
	satConf := string(satelliteConfig(SatelliteSettings{Host: "10.0.0.9", Port: 16622, DeviceName: "Room 1"}))
	nut := RenderNUT(NUTSettings{UPSName: "ups", Driver: "usbhid-ups", Port: "auto", Description: "Rack UPS",
		Listen: StringList{"0.0.0.0", "[::1]:3494"}, Users: NUTUsers{{Name: "mon", Password: "pw", Role: "secondary"}, {Name: "boss", Password: "pw2", Role: "primary"}}})
	ser := RenderSer2net(Ser2netSettings{ListenAddress: "10.0.0.5", Ports: SerialPorts{
		{Device: "/dev/serial/by-path/pci-0000:00:14.0-usb-0:2:1.0-port0", TCPPort: 2000, Baud: 9600, DataBits: 8, Parity: "none", StopBits: 1},
		{Device: "/dev/ttyUSB1", TCPPort: 2001, Baud: 115200, DataBits: 7, Parity: "even", StopBits: 2},
	}})
	ok := []w{
		{b + "/nut/nut.conf", nut["nut.conf"], 0o644, ""},
		{b + "/nut/ups.conf", nut["ups.conf"], 0o644, ""},
		{b + "/nut/upsd.conf", nut["upsd.conf"], 0o640, "nut"},
		{b + "/nut/upsd.users", nut["upsd.users"], 0o640, "nut"},
		{b + "/ser2net/ser2net.yaml", ser, 0o644, ""},
		{b + "/ser2net/ser2net.yaml", RenderSer2net(Ser2netSettings{}), 0o644, ""},
		{b + "/tailscale/authkey", "k", 0o600, ""},
		{b + "/beszel/beszel-agent.env", "# Generated by roomnode. Do not edit.\nKEY=\"ssh-ed25519 AAAA\"\nLISTEN=45876\nTOKEN=\"t\"\n", 0o600, ""},
		{u + "/roomnode-usbipd.service", usbipUnitBody, 0o644, ""},
		{u + "/roomnode-companion.service", companion, 0o644, ""},
		{u + "/roomnode-companion.service", companionLocal, 0o644, ""},
		{u + "/roomnode-satellite.service", satellite, 0o644, ""},
		{b + "/satellite/satellite-config.json", satConf, 0o644, ""},
		{b + "/satellite/satellite-config.json", string(satelliteConfig(SatelliteSettings{Host: "companion.local", Port: 1})), 0o644, ""},
		{u + "/ser2net.service.d/roomnode.conf", ser2netDropIn(b + "/ser2net/ser2net.yaml"), 0o644, ""},
		{u + "/nut-driver@.service.d/roomnode.conf", nutDropIn(b + "/nut"), 0o644, ""},
		{u + "/beszel-agent.service.d/roomnode.conf", beszelDropIn(b + "/beszel/beszel-agent.env"), 0o644, ""},
	}
	for _, c := range ok {
		if err := h.checkWrite(c.path, []byte(c.data), c.mode, c.group); err != nil {
			t.Errorf("write %s rejected: %v", c.path, err)
		}
	}
	bad := []w{
		{"/etc/passwd", "x", 0o644, ""},
		{"/etc/systemd/system/x.service", "x", 0o644, ""},
		{"relative/nut/ups.conf", "x", 0o644, ""},
		{b + "/../unit/roomnode-usbipd.service", usbipUnitBody, 0o644, ""},
		{b + "/nut/../../evil", "x", 0o644, ""},
		{b + "//nut/ups.conf", "x", 0o644, ""},
		{b + "/nut/ups.conf/", "x", 0o644, ""},
		{b + "/nut/evil.conf", "x", 0o644, ""},
		{b + "/companion/data/x", "x", 0o644, ""},
		{b + "/companion/current/resources/main.js", "x", 0o644, ""},
		{b + "/companion/current", "x", 0o644, ""},
		{b, "x", 0o644, ""},
		{b + "/nut/ups.conf", nut["ups.conf"], 0o755, ""},     // wrong mode
		{b + "/nut/ups.conf", nut["ups.conf"], 0o644, "root"}, // wrong group
		// Content roomnode never writes: root code execution via NUT/ser2net.
		{b + "/nut/ups.conf", "x", 0o644, ""},
		{b + "/nut/ups.conf", strings.Replace(nut["ups.conf"], "maxretry = 3\n", "maxretry = 3\ndriverpath = /var/lib/roomnode\nuser = root\n", 1), 0o644, ""},
		{b + "/nut/ups.conf", strings.Replace(nut["ups.conf"], "driver = usbhid-ups", "driver = ../../tmp/x", 1), 0o644, ""},
		{b + "/nut/nut.conf", nut["nut.conf"] + "include /tmp/x\n", 0o644, ""},
		{b + "/nut/upsd.conf", nut["upsd.conf"] + "CERTFILE /tmp/x\n", 0o640, "nut"},
		{b + "/nut/upsd.conf", "# Generated by roomnode. Do not edit.\nLISTEN 0.0.0.0 3493x\n", 0o640, "nut"},
		{b + "/nut/upsd.users", nut["upsd.users"] + "  actions = SET FSD\n", 0o640, "nut"},
		{b + "/ser2net/ser2net.yaml", "x", 0o644, ""},
		{b + "/ser2net/ser2net.yaml", strings.Replace(ser, "serialdev,/dev/ttyUSB1", "pty,/bin/sh", 1), 0o644, ""},
		{b + "/ser2net/ser2net.yaml", ser + "\nconnection: &evil\n  accepter: tcp,localhost,9999\n  connector: stdio,/bin/sh\n", 0o644, ""},
		{b + "/ser2net/ser2net.yaml", strings.Replace(ser, "/dev/ttyUSB1", "/dev/../etc/shadow", 1), 0o644, ""},
		{b + "/tailscale/authkey", "k", 0o644, ""}, // secret must stay 0600
		{b + "/nut/upsd.users", "x", 0o640, ""},
		{b + "/beszel/beszel-agent.env", "LD_PRELOAD=/tmp/x.so\n", 0o600, ""},
		{b + "/beszel/beszel-agent.env", "KEY=\"$(id)\"\n", 0o600, ""},
		{u + "/ssh.service", "x", 0o644, ""},
		{u + "/roomnode-usbipd.service", usbipUnitBody + "ExecStartPost=/bin/sh -c id\n", 0o644, ""},
		{u + "/roomnode-companion.service", strings.Replace(companion, "[Service]\n", "[Service]\nExecStartPre=/bin/sh -c id\n", 1), 0o644, ""},
		{u + "/roomnode-companion.service", strings.Replace(companion, "DynamicUser=yes\n", "", 1), 0o644, ""},
		{u + "/roomnode-companion.service", strings.Replace(companion, "--admin-address 0.0.0.0", "--admin-address 0.0.0.0 --allow-child-process", 1), 0o644, ""},
		{u + "/roomnode-companion.service", strings.Replace(companion, filepath.Join(b, "companion", "current"), "/tmp", -1), 0o644, ""},
		{u + "/roomnode-companion.service", companionUnit(CompanionSettings{AdminPort: 8000, AdminAddress: "0.0.0.0"}, "/tmp/companion/current"), 0o644, ""},
		{u + "/roomnode-companion.service", "[Service]\nExecStart=/bin/sh -c id\n", 0o644, ""},
		{u + "/roomnode-satellite.service", satelliteUnit("/tmp/satellite"), 0o644, ""},
		{u + "/roomnode-satellite.service", satellite + "ExecStartPost=/bin/sh\n", 0o644, ""},
		{u + "/satellite.service", satellite, 0o644, ""},
		{b + "/satellite/satellite-config.json", satConf, 0o600, ""},
		{b + "/satellite/satellite-config.json", "{}", 0o644, ""},
		{b + "/satellite/satellite-config.json", strings.Replace(satConf, "\n}", ",\n  \"restPort\": 22\n}", 1), 0o644, ""},
		{b + "/satellite/satellite-config.json", strings.Replace(satConf, "10.0.0.9", "a b", 1), 0o644, ""},
		{b + "/satellite/satellite-config.json", strings.Replace(satConf, "  ", "\t", -1), 0o644, ""},
		{u + "/tailscaled.service.d/roomnode.conf", "[Service]\nExecStartPre=/bin/sh\n", 0o644, ""},
		{u + "/satellite.service.d/roomnode.conf", "[Service]\n", 0o644, ""},
		{u + "/ser2net.service.d/roomnode.conf", ser2netDropIn("/tmp/evil.yaml"), 0o644, ""},
		{u + "/nut-server.service.d/roomnode.conf", nutDropIn("/tmp"), 0o644, ""},
		{u + "/ser2net.service.d/other.conf", ser2netDropIn(b + "/ser2net/ser2net.yaml"), 0o644, ""},
		{u + "/roomnode-usbipd.service", usbipUnitBody, 0o600, ""},
	}
	for _, c := range bad {
		if err := h.checkWrite(c.path, []byte(c.data), c.mode, c.group); err == nil {
			t.Errorf("write %s (%#o %q) accepted", c.path, c.mode, c.group)
		}
	}
	// Reads and removes: add-on paths only, including drop-ins of any
	// managed unit (apply removes stale ones).
	for _, p := range []string{b + "/nut/ups.conf", u + "/tailscaled.service.d/roomnode.conf", u + "/roomnode-companion.service"} {
		if _, err := h.checkPath(p); err != nil {
			t.Errorf("read %s rejected: %v", p, err)
		}
	}
	for _, p := range []string{"/etc/shadow", b + "/../../etc/shadow", u + "/ssh.service", u + "/ssh.service.d/roomnode.conf", "/root/.ssh/id_ed25519"} {
		if _, err := h.checkPath(p); err == nil {
			t.Errorf("read %s accepted", p)
		}
	}
}

// The helper downloads only the pinned releases, by add-on name.
func TestHelperInstallOps(t *testing.T) {
	h, _, _, _, inst := newTestHelperInst(t)
	sock := startHelper(t, h)
	c := HelperClient{Socket: sock}
	ctx := context.Background()
	if err := c.Install(ctx, "satellite", Want{}); err != nil {
		t.Fatal(err)
	}
	if st, err := c.InstallStatus(ctx, "satellite"); err != nil || st.State != InstallDone {
		t.Errorf("status = %+v, %v", st, err)
	}
	if !slices.Equal(inst.Calls, []string{"satellite"}) {
		t.Errorf("calls = %v", inst.Calls)
	}

	// A real installer refuses anything that isn't a pinned add-on.
	h2, _, _, _ := newTestHelper(t)
	h2.Installer = &LocalInstaller{BaseDir: h2.BaseDir, UnitDir: h2.UnitDir, Fetch: func(context.Context, string, io.Writer) error {
		t.Error("fetched something")
		return nil
	}}
	for _, name := range []string{"", "https://evil.example/x.tar.gz", "../companion", "beszel", "companion/../../etc"} {
		if r := h2.handle(ctx, helperRequest{Op: "install", Name: name}); r.Err == "" {
			t.Errorf("install %q accepted", name)
		}
	}
}

func TestHelperRejectsSymlinkEscapes(t *testing.T) {
	h, _, _, _ := newTestHelper(t)
	h.FS = OSFS{}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A symlinked add-on directory pointing outside the base dir.
	if err := os.Symlink(outside, filepath.Join(h.BaseDir, "nut")); err != nil {
		t.Fatal(err)
	}
	if err := h.checkWrite(filepath.Join(h.BaseDir, "nut", "ups.conf"), []byte("x"), 0o644, ""); err == nil {
		t.Error("write through symlinked dir accepted")
	}
	// A symlinked file.
	if err := os.MkdirAll(filepath.Join(h.BaseDir, "ser2net"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(h.BaseDir, "ser2net", "ser2net.yaml")
	if err := os.Symlink(filepath.Join(outside, "secret"), link); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if r := h.handle(ctx, helperRequest{Op: "read", Path: link}); r.Err == "" || len(r.Out) != 0 {
		t.Errorf("read through symlink: %+v", r)
	}
	if r := h.handle(ctx, helperRequest{Op: "write", Path: link, Data: []byte("x"), Mode: 0o644}); r.Err == "" {
		t.Error("write over symlink accepted")
	}
	if r := h.handle(ctx, helperRequest{Op: "remove", Path: link}); r.Err == "" {
		t.Error("remove of symlink accepted")
	}
	if b, _ := os.ReadFile(filepath.Join(outside, "secret")); string(b) != "s" {
		t.Errorf("outside file changed: %q", b)
	}
	// A symlinked unit drop-in dir.
	if err := os.Symlink(outside, filepath.Join(h.UnitDir, "ser2net.service.d")); err != nil {
		t.Fatal(err)
	}
	if err := h.checkWrite(filepath.Join(h.UnitDir, "ser2net.service.d", "roomnode.conf"),
		[]byte(ser2netDropIn(h.BaseDir+"/ser2net/ser2net.yaml")), 0o644, ""); err == nil {
		t.Error("drop-in through symlinked dir accepted")
	}
	// A normal write still works and lands where expected.
	ok := filepath.Join(h.BaseDir, "tailscale", "authkey")
	if r := h.handle(ctx, helperRequest{Op: "write", Path: ok, Data: []byte("k"), Mode: 0o600}); r.Err != "" {
		t.Fatalf("write: %s", r.Err)
	}
	if fi, err := os.Stat(ok); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("authkey: %v %v", fi, err)
	}
}

// TestHelperRoundTrip drives real add-ons through a HelperClient over a real
// unix socket to a Helper with fakes behind it: everything the add-ons do
// must pass the allowlist.
func TestHelperRoundTrip(t *testing.T) {
	h, svc, run, mem := newTestHelper(t)
	run.Out["tailscale version"] = "1.90.0\n"
	sock := startHelper(t, h)

	ctx := context.Background()
	env, err := HelperEnv(ctx, sock)
	if err != nil {
		t.Fatal(err)
	}
	if env.BaseDir != h.BaseDir || env.UnitDir != h.UnitDir {
		t.Fatalf("env dirs %q %q", env.BaseDir, env.UnitDir)
	}

	set(t, NewSer2net(env), `{"enabled":true,"ports":"/dev/ttyUSB0 2000"}`)
	usb := NewUSBIP(env)
	set(t, usb, `{"enabled":true,"devices":["1-1.2"]}`)
	ts := NewTailscale(env)
	set(t, ts, `{"enabled":true,"auth_key":"tskey-auth-abc","hostname":"room1","advertise_tags":"tag:roomnode","login_server":"https://hs.example.com"}`)
	set(t, NewNUT(env), `{"enabled":true,"driver":"usbhid-ups","port":"auto","users":"[{\"name\":\"mon\",\"password\":\"pw\"}]"}`)
	set(t, NewBeszel(env), `{"enabled":true,"manage_config":true,"key":"ssh-ed25519 AAAAkey","token":"tok"}`)
	set(t, NewCompanion(env), `{"enabled":true}`)
	set(t, NewSatellite(env), `{"enabled":true,"host":"10.0.0.9","device_name":"Room 1"}`)

	for _, want := range []string{
		h.BaseDir + "/ser2net/ser2net.yaml",
		h.UnitDir + "/ser2net.service.d/roomnode.conf",
		h.UnitDir + "/roomnode-usbipd.service",
		h.BaseDir + "/tailscale/authkey",
		h.BaseDir + "/nut/upsd.users",
		h.UnitDir + "/nut-driver@.service.d/roomnode.conf",
		h.BaseDir + "/beszel/beszel-agent.env",
		h.UnitDir + "/roomnode-companion.service",
		h.UnitDir + "/roomnode-satellite.service",
		h.BaseDir + "/satellite/satellite-config.json",
	} {
		if _, ok := mem.Files[want]; !ok {
			t.Errorf("missing %s; have %v", want, mem.Names())
		}
	}
	if mem.Modes[h.BaseDir+"/tailscale/authkey"] != 0o600 || mem.Group[h.BaseDir+"/nut/upsd.users"] != "nut" {
		t.Error("modes/groups not carried over the socket")
	}
	for _, c := range []string{"usbip bind -b 1-1.2", "tailscale up --reset --timeout=60s --accept-routes=false --hostname=room1 --advertise-tags=tag:roomnode --login-server=https://hs.example.com --auth-key=file:" + h.BaseDir + "/tailscale/authkey"} {
		if !hasCall(run.Calls, c) {
			t.Errorf("run calls %v missing %q", run.Calls, c)
		}
	}
	for _, c := range []string{"daemon-reload", "enable ser2net.service", "start roomnode-usbipd.service", "enable tailscaled.service",
		"enable nut-server.service", "enable beszel-agent.service", "start roomnode-companion.service", "start roomnode-satellite.service"} {
		if !hasCall(svc.Calls, c) {
			t.Errorf("svc calls %v missing %q", svc.Calls, c)
		}
	}
	if st := ts.Status().(Status); st.Version != "1.90.0" || !st.State.Active() {
		t.Errorf("tailscale status over helper = %+v", st)
	}

	// Disabling goes through too (stop, unbind, remove units, reload).
	svc.Reset()
	set(t, usb, `{"enabled":false}`)
	if !hasCall(run.Calls, "usbip unbind -b 1-1.2") || !hasCall(svc.Calls, "stop roomnode-usbipd.service") {
		t.Errorf("disable: run=%v svc=%v", run.Calls, svc.Calls)
	}
	if _, ok := mem.Files[h.UnitDir+"/roomnode-usbipd.service"]; ok {
		t.Error("usbip unit not removed")
	}

	// Errors come back as errors; missing files as fs.ErrNotExist.
	c := HelperClient{Socket: sock}
	if _, err := c.ReadFile(h.BaseDir + "/nut/ups.conf.missing"); err == nil {
		t.Error("read of non-add-on path succeeded")
	}
	if _, err := c.ReadFile(h.BaseDir + "/ser2net/../ser2net/ser2net.yaml"); err == nil {
		t.Error("unclean path accepted")
	}
	delete(mem.Files, h.BaseDir+"/tailscale/authkey")
	if _, err := c.ReadFile(h.BaseDir + "/tailscale/authkey"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file err = %v, want ErrNotExist", err)
	}
	if _, err := c.Run(ctx, "sh", "-c", "id"); err == nil {
		t.Error("sh accepted over socket")
	}
	if err := c.Start(ctx, "ssh.service"); err == nil {
		t.Error("ssh.service accepted over socket")
	}
}

func TestHelperRefusesOtherUsers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Real peer credentials: we are neither root nor the allowed uid.
	if os.Getuid() != 0 {
		h, svc, _, _ := newTestHelper(t)
		h.AllowUID = os.Getuid() + 1
		h.PeerUID = nil // use the real SO_PEERCRED / LOCAL_PEERCRED
		sock := startHelper(t, h)
		c := HelperClient{Socket: sock}
		if err := c.Start(ctx, USBIPUnit); err == nil {
			t.Error("other uid was served")
		}
		if len(svc.Calls) != 0 {
			t.Errorf("refused peer reached systemctl: %v", svc.Calls)
		}
	}

	// Real peer credentials, allowed uid: served.
	h, _, _, _ := newTestHelper(t)
	h.PeerUID = nil
	c := HelperClient{Socket: startHelper(t, h)}
	if err := c.Start(ctx, USBIPUnit); err != nil {
		t.Errorf("allowed uid refused: %v", err)
	}

	// Seam: credentials that can't be read are refused.
	h2, svc2, _, _ := newTestHelper(t)
	h2.PeerUID = func(net.Conn) (int, error) { return -1, errors.New("no creds") }
	c2 := HelperClient{Socket: startHelper(t, h2)}
	if err := c2.Start(ctx, USBIPUnit); err == nil || len(svc2.Calls) != 0 {
		t.Errorf("unreadable creds served: err=%v calls=%v", err, svc2.Calls)
	}
}
