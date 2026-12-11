package addons

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/config"
)

type rig struct {
	svc  *FakeServices
	run  *FakeRunner
	fs   *MemFS
	inst *FakeInstaller
	env  Env

	unitEnv map[string]string
}

func newRig() *rig {
	r := &rig{svc: NewFakeServices(), run: NewFakeRunner(), fs: NewMemFS(), inst: NewFakeInstaller()}
	r.env = Env{BaseDir: "/var/lib/roomnode/addons", UnitDir: "/run/systemd/system", Services: r.svc, Run: r.run, FS: r.fs,
		UnitEnv:   func(context.Context, string) (map[string]string, error) { return r.unitEnv, nil },
		Installer: r.inst}
	return r
}

func set(t *testing.T, s interface{ Set(json.RawMessage) error }, js string) {
	t.Helper()
	if err := s.Set(json.RawMessage(js)); err != nil {
		t.Fatalf("Set(%s): %v", js, err)
	}
}

func hasCall(calls []string, want string) bool { return slices.Contains(calls, want) }

func TestSatelliteGeneratedUnitAndConfig(t *testing.T) {
	r := newRig()
	a := NewSatellite(r.env)
	set(t, a, `{"enabled":true,"host":"10.1.2.3","device_name":"Room 101"}`)

	cfg := string(r.fs.Files["/var/lib/roomnode/addons/satellite/satellite-config.json"])
	want := "{\n  \"installationName\": \"Room 101\",\n  \"remoteIp\": \"10.1.2.3\",\n  \"remotePort\": 16622,\n  \"remoteProtocol\": \"tcp\"\n}\n"
	if cfg != want {
		t.Errorf("config = %q, want %q", cfg, want)
	}
	unit := string(r.fs.Files["/run/systemd/system/roomnode-satellite.service"])
	cur := "/var/lib/roomnode/addons/satellite/current"
	for _, w := range []string{
		"ConditionPathExists=" + cur + "/satellite/dist/main.js\n",
		"DynamicUser=yes\n", "SupplementaryGroups=roomnode-surfaces\n", "StateDirectory=roomnode-satellite\n",
		"ExecStart=" + cur + "/node-runtimes/node26/bin/node " + cur + "/satellite/dist/main.js %S/roomnode-satellite/satellite-config.json\n",
		" /var/lib/roomnode/addons/satellite/satellite-config.json %S/roomnode-satellite/satellite-config.json\n",
	} {
		if !strings.Contains(unit, w) {
			t.Errorf("unit lacks %q:\n%s", w, unit)
		}
	}
	if strings.Contains(unit, "$") {
		t.Error("unit has a $, which systemd would expand")
	}
	if !slices.Equal(r.inst.Calls, []string{"satellite"}) {
		t.Errorf("install calls = %v", r.inst.Calls)
	}
	if want := []string{"daemon-reload", "start roomnode-satellite.service"}; !slices.Equal(r.svc.Calls, want) {
		t.Errorf("calls = %v", r.svc.Calls)
	}
	// A new address rewrites the config and restarts.
	r.svc.Reset()
	set(t, a, `{"host":"10.1.2.4"}`)
	if !hasCall(r.svc.Calls, "restart roomnode-satellite.service") {
		t.Errorf("calls = %v", r.svc.Calls)
	}
	// Same value again: no-op.
	r.svc.Reset()
	set(t, a, `{"host":"10.1.2.4"}`)
	if len(r.svc.Calls) != 0 {
		t.Errorf("repeat Set made calls %v", r.svc.Calls)
	}
	// Without an address Companion sets the connection: roomnode leaves
	// it alone and names the device after it.
	hostname = func() (string, error) { return "room-102", nil }
	defer func() { hostname = os.Hostname }()
	r2 := newRig()
	set(t, NewSatellite(r2.env), `{"enabled":true}`)
	if got := string(r2.fs.Files["/var/lib/roomnode/addons/satellite/satellite-config.json"]); got != "{\n  \"installationName\": \"room-102\"\n}\n" {
		t.Errorf("config without host = %q", got)
	}
	r.svc.Reset()
	set(t, a, `{"enabled":false}`)
	if want := []string{"stop roomnode-satellite.service", "daemon-reload"}; !slices.Equal(r.svc.Calls, want) {
		t.Errorf("calls = %v", r.svc.Calls)
	}
}

// Settings stored by older versions (container Companion, adopted
// satellite.service) still load; the old keys are dropped.
func TestLegacyStreamDeckSettingsLoad(t *testing.T) {
	r := newRig()
	c := NewCompanion(r.env)
	set(t, c, `{"enabled":true,"runtime":"container","engine":"docker","image":"ghcr.io/bitfocus/companion/companion:latest","binary":"/opt/companion/companion_headless.sh","admin_port":8001,"admin_address":"0.0.0.0"}`)
	if got := c.Settings(); !got.Enabled || got.AdminPort != 8001 {
		t.Errorf("companion = %+v", got)
	}
	b, _ := json.Marshal(c.Get())
	if strings.Contains(string(b), "runtime") || strings.Contains(string(b), "image") {
		t.Errorf("old keys kept: %s", b)
	}
	s := NewSatellite(r.env)
	set(t, s, `{"enabled":false,"manage_config":false,"host":"10.0.0.5","port":16622,"device_name":"Hall","config_path":"/home/satellite/satellite-config.json"}`)
	if got := s.Settings(); got.Host != "10.0.0.5" || got.DeviceName != "Hall" {
		t.Errorf("satellite = %+v", got)
	}
	// Other unknown keys are still refused.
	if err := c.Set(json.RawMessage(`{"bogus":1}`)); err == nil {
		t.Error("unknown key accepted")
	}
}

// any2 lets the test pass a typed addon to AdoptAll.
type any2 = interface {
	Name() string
	Title() string
	Get() any
	Set(json.RawMessage) error
	Status() any
}

func TestValidationRejectsWithoutChangingState(t *testing.T) {
	cases := []struct {
		name string
		mk   func(Env) any2
		good string
		bad  []string
	}{
		{"ser2net", func(e Env) any2 { return NewSer2net(e) },
			`{"enabled":true,"ports":"/dev/ttyUSB0 2000"}`,
			[]string{
				`{"ports":"/dev/ttyUSB0 2000 12345"}`,                  // bad baud
				`{"ports":"/dev/ttyUSB0 2000\n/dev/ttyUSB1 2000"}`,     // dup port
				`{"ports":"/etc/passwd 2000"}`,                         // not /dev
				`{"ports":[{"device":"/dev/ttyS0","tcp_port":70000}]}`, // port range
				`{"bogus":1}`, // unknown field
			}},
		{"tailscale", func(e Env) any2 { return NewTailscale(e) },
			`{"enabled":true,"hostname":"room1"}`,
			[]string{`{"advertise_tags":"roomnode"}`, `{"hostname":"a b"}`, `{"auth_key":"x\ny"}`}},
		{"nut", func(e Env) any2 { return NewNUT(e) },
			`{"enabled":true}`,
			[]string{`{"driver":"rm -rf"}`, `{"users":[{"name":"a","password":""}]}`, `{"listen":"not-an-ip"}`, `{"users":[{"name":"a","password":"p","role":"boss"}]}`}},
		{"usbip", func(e Env) any2 { return NewUSBIP(e) },
			`{"enabled":true,"devices":["1-1"]}`,
			[]string{`{"devices":"1-1\n1-1"}`, `{"devices":["usb1"]}`}},
		{"companion", func(e Env) any2 { return NewCompanion(e) },
			`{"enabled":true}`,
			[]string{`{"admin_port":0}`, `{"admin_address":"a b"}`, `{"admin_address":"1.2.3.4 --allow-child-process"}`, `{"bogus":1}`}},
		{"beszel", func(e Env) any2 { return NewBeszel(e) },
			`{"enabled":true,"manage_config":true,"key":"ssh-ed25519 AAAA"}`,
			[]string{`{"key":"ssh-rsa AAAA"}`, `{"port":0}`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig()
			a := c.mk(r.env)
			set(t, a, c.good)
			before, _ := json.Marshal(a.Get())
			files := r.fs.Names()
			for _, bad := range c.bad {
				r.svc.Reset()
				r.run.Calls = nil
				if err := a.Set(json.RawMessage(bad)); err == nil {
					t.Errorf("Set(%s) succeeded, want error", bad)
				}
				after, _ := json.Marshal(a.Get())
				if string(after) != string(before) {
					t.Errorf("Set(%s) changed settings:\n%s\n%s", bad, before, after)
				}
				if len(r.svc.Calls)+len(r.run.Calls) != 0 || !slices.Equal(files, r.fs.Names()) {
					t.Errorf("Set(%s) had side effects: %v %v", bad, r.svc.Calls, r.run.Calls)
				}
			}
		})
	}
}

func TestSer2netRenderAndDropIn(t *testing.T) {
	r := newRig()
	a := NewSer2net(r.env)
	set(t, a, `{"enabled":true,"ports":"/dev/ttyUSB0 2000\n/dev/serial/by-id/usb-FTDI 2001 115200 7E2"}`)
	want := `%YAML 1.1
---
# Generated by roomnode. Do not edit.

connection: &port2000
  accepter: tcp,2000
  enable: on
  options:
    kickolduser: true
  connector: serialdev,/dev/ttyUSB0,9600n81,local

connection: &port2001
  accepter: tcp,2001
  enable: on
  options:
    kickolduser: true
  connector: serialdev,/dev/serial/by-id/usb-FTDI,115200e72,local
`
	if got := string(r.fs.Files["/var/lib/roomnode/addons/ser2net/ser2net.yaml"]); got != want {
		t.Errorf("ser2net.yaml:\n%s\nwant:\n%s", got, want)
	}
	dropIn := string(r.fs.Files["/run/systemd/system/ser2net.service.d/roomnode.conf"])
	if !strings.Contains(dropIn, "ExecStart=\nExecStart=/usr/sbin/ser2net -n -c /var/lib/roomnode/addons/ser2net/ser2net.yaml") {
		t.Errorf("drop-in = %q", dropIn)
	}
	if want := []string{"daemon-reload", "enable ser2net.service"}; !slices.Equal(r.svc.Calls, want) {
		t.Errorf("calls = %v, want %v", r.svc.Calls, want)
	}

	// Disable: unit disabled, drop-in removed, daemon reloaded.
	r.svc.Reset()
	set(t, a, `{"enabled":false}`)
	if want := []string{"disable ser2net.service", "daemon-reload"}; !slices.Equal(r.svc.Calls, want) {
		t.Errorf("disable calls = %v, want %v", r.svc.Calls, want)
	}
	if _, ok := r.fs.Files["/run/systemd/system/ser2net.service.d/roomnode.conf"]; ok {
		t.Error("drop-in not removed on disable")
	}
	// Get returns structured ports, which round-trip through Set.
	b, _ := json.Marshal(a.Get())
	if !strings.Contains(string(b), `"baud":115200`) {
		t.Errorf("Get = %s", b)
	}
	r.svc.Reset()
	if err := a.Set(b); err != nil || len(r.svc.Calls) != 0 {
		t.Errorf("round-trip Set: err=%v calls=%v", err, r.svc.Calls)
	}
}

func TestNUTRenderAndSecrets(t *testing.T) {
	r := newRig()
	a := NewNUT(r.env)
	set(t, a, `{"enabled":true,"description":"Rack UPS","listen":"0.0.0.0\n127.0.0.1:3494","users":[{"name":"monuser","password":"s3cret"}]}`)
	dir := "/var/lib/roomnode/addons/nut/"
	checks := map[string]string{
		"nut.conf":   "MODE=netserver\n",
		"ups.conf":   "[ups]\n  driver = usbhid-ups\n  port = auto\n  desc = \"Rack UPS\"\n",
		"upsd.conf":  "LISTEN 0.0.0.0 3493\nLISTEN 127.0.0.1 3494\n",
		"upsd.users": "[monuser]\n  password = \"s3cret\"\n  upsmon secondary\n",
	}
	for f, want := range checks {
		if got := string(r.fs.Files[dir+f]); !strings.Contains(got, want) {
			t.Errorf("%s = %q, want it to contain %q", f, got, want)
		}
	}
	if r.fs.Modes[dir+"upsd.users"] != 0o640 || r.fs.Group[dir+"upsd.users"] != "nut" {
		t.Errorf("upsd.users mode %v group %q", r.fs.Modes[dir+"upsd.users"], r.fs.Group[dir+"upsd.users"])
	}
	if !strings.Contains(string(r.fs.Files["/run/systemd/system/nut-server.service.d/roomnode.conf"]), "NUT_CONFPATH="+strings.TrimSuffix(dir, "/")) {
		t.Error("missing NUT_CONFPATH drop-in")
	}
	// Get keeps the real password (the store persists it)...
	if g, _ := json.Marshal(a.Get()); !strings.Contains(string(g), "s3cret") {
		t.Errorf("Get lost the password: %s", g)
	}
	// ...Public hides it; sending that back keeps the stored one.
	b, _ := json.Marshal(a.Public())
	if strings.Contains(string(b), "s3cret") {
		t.Fatalf("Get leaked password: %s", b)
	}
	r.svc.Reset()
	set(t, a, string(b))
	if len(r.svc.Calls) != 0 || a.Settings().Users[0].Password != "s3cret" {
		t.Errorf("redacted round trip changed things: %v %+v", r.svc.Calls, a.Settings().Users)
	}
}

func TestCompanionGeneratedUnit(t *testing.T) {
	r := newRig()
	a := NewCompanion(r.env)
	set(t, a, `{"enabled":true}`)
	unit := string(r.fs.Files["/run/systemd/system/roomnode-companion.service"])
	cur := "/var/lib/roomnode/addons/companion/current"
	for _, want := range []string{
		"ConditionPathExists=" + cur + "/resources/main.js\n",
		"DynamicUser=yes\n", "SupplementaryGroups=roomnode-surfaces\n", "ProtectSystem=strict\n", "NoNewPrivileges=yes\n",
		"WorkingDirectory=" + cur + "/resources\n",
		"ExecStart=" + cur + "/resources/node-runtimes/main/bin/node " + cur + "/resources/main.js --admin-port 8000 --admin-address 0.0.0.0 --config-dir %S/roomnode-companion\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	for _, bad := range []string{"docker", "podman", "User=root"} {
		if strings.Contains(unit, bad) {
			t.Errorf("unit has %q", bad)
		}
	}
	if want := []string{"daemon-reload", "start roomnode-companion.service"}; !slices.Equal(r.svc.Calls, want) {
		t.Errorf("calls = %v", r.svc.Calls)
	}
	if !slices.Equal(r.inst.Calls, []string{"companion"}) {
		t.Errorf("install calls = %v", r.inst.Calls)
	}
	st := a.Status().(Status)
	if st.Download == nil || st.Download.State != InstallDone || st.Version != Releases["companion"].Version {
		t.Errorf("status = %+v", st)
	}
	r.svc.Reset()
	set(t, a, `{"admin_port":8888}`)
	if want := []string{"daemon-reload", "restart roomnode-companion.service"}; !slices.Equal(r.svc.Calls, want) {
		t.Errorf("calls = %v", r.svc.Calls)
	}
	if !strings.Contains(string(r.fs.Files["/run/systemd/system/roomnode-companion.service"]), "--admin-port 8888") {
		t.Error("port not rendered")
	}
	// A download in progress shows in the status.
	r.inst.States["companion"] = InstallStatus{State: InstallDownloading, Title: "Companion", Version: "5.1.4", Done: 50, Total: 200}
	if d := a.Status().(Status).Download; d == nil || d.Summary() != "Downloading Companion 5.1.4: 25%" {
		t.Errorf("download = %+v", d)
	}
	// A failing install fails the Set.
	r.inst.Err = errors.New("no network")
	if err := a.Set(json.RawMessage(`{"admin_port":8889}`)); err == nil || !strings.Contains(err.Error(), "no network") {
		t.Errorf("err = %v", err)
	}
	r.inst.Err = nil
	r.svc.Reset()
	set(t, a, `{"enabled":false}`)
	if want := []string{"stop roomnode-companion.service", "daemon-reload"}; !slices.Equal(r.svc.Calls, want) {
		t.Errorf("calls = %v", r.svc.Calls)
	}
	if len(r.fs.Names()) != 0 {
		t.Errorf("files left: %v", r.fs.Names())
	}
	if a.Status().(Status).Download != nil {
		t.Error("download status shown while off")
	}
}

func TestDisabledUninstalledUnitIsNoop(t *testing.T) {
	r := newRig()
	a := NewTailscale(r.env)
	set(t, a, `{"enabled":false}`)
	if len(r.svc.Calls) != 0 || len(r.run.Calls) != 0 {
		t.Errorf("calls on missing unit: %v %v", r.svc.Calls, r.run.Calls)
	}
}

func TestUSBIPBindUnbind(t *testing.T) {
	r := newRig()
	a := NewUSBIP(r.env)
	set(t, a, `{"enabled":true,"devices":"1-1\n1-2"}`)
	if want := []string{"usbip bind -b 1-1", "usbip bind -b 1-2"}; !slices.Equal(r.run.Calls, want) {
		t.Errorf("run = %v", r.run.Calls)
	}
	r.run.Calls = nil
	set(t, a, `{"devices":["1-2","2-1.4"]}`)
	if want := []string{"usbip unbind -b 1-1", "usbip bind -b 2-1.4"}; !slices.Equal(r.run.Calls, want) {
		t.Errorf("run = %v", r.run.Calls)
	}
	r.run.Calls = nil
	set(t, a, `{"enabled":false}`)
	if want := []string{"usbip unbind -b 1-2", "usbip unbind -b 2-1.4"}; !slices.Equal(r.run.Calls, want) {
		t.Errorf("run = %v", r.run.Calls)
	}
	if !hasCall(r.svc.Calls, "stop roomnode-usbipd.service") {
		t.Errorf("svc = %v", r.svc.Calls)
	}
}

func TestBindFailureReportedAndRetried(t *testing.T) {
	r := newRig()
	r.run.Err["usbip bind -b 1-1"] = errors.New("device not found")
	a := NewUSBIP(r.env)
	if err := a.Set(json.RawMessage(`{"enabled":true,"devices":["1-1"]}`)); err == nil {
		t.Fatal("want error")
	}
	if st := a.Status().(Status); !strings.Contains(st.Error, "device not found") {
		t.Errorf("status error = %q", st.Error)
	}
	// Same value again retries because the last apply failed.
	delete(r.run.Err, "usbip bind -b 1-1")
	r.run.Calls = nil
	set(t, a, `{"enabled":true,"devices":["1-1"]}`)
	if st := a.Status().(Status); st.Error != "" {
		t.Errorf("error not cleared: %q", st.Error)
	}
}

func TestTailscaleUp(t *testing.T) {
	r := newRig()
	r.run.Out["tailscale version"] = "1.90.0\n  tailscale commit: x\n"
	a := NewTailscale(r.env)
	set(t, a, `{"enabled":true,"auth_key":"tskey-auth-abc","hostname":"room1","advertise_tags":"tag:roomnode\ntag:av","accept_routes":true}`)
	key := "/var/lib/roomnode/addons/tailscale/authkey"
	if string(r.fs.Files[key]) != "tskey-auth-abc" || r.fs.Modes[key] != 0o600 {
		t.Errorf("auth key file %q mode %v", r.fs.Files[key], r.fs.Modes[key])
	}
	want := "tailscale up --reset --timeout=60s --accept-routes=true --hostname=room1 --advertise-tags=tag:roomnode,tag:av --auth-key=file:" + key
	if !hasCall(r.run.Calls, want) {
		t.Errorf("run = %v\nwant %s", r.run.Calls, want)
	}
	for _, c := range r.run.Calls {
		if strings.Contains(c, "tskey-auth-abc") {
			t.Error("auth key on command line")
		}
	}
	if !hasCall(r.svc.Calls, "enable tailscaled.service") {
		t.Errorf("svc = %v", r.svc.Calls)
	}
	if b, _ := json.Marshal(a.Public()); strings.Contains(string(b), "tskey") {
		t.Errorf("Public leaked key: %s", b)
	}
	if st := a.Status().(Status); st.Version != "1.90.0" {
		t.Errorf("version = %q", st.Version)
	}
	r.run.Calls = nil
	set(t, a, `{"enabled":false}`)
	if !hasCall(r.run.Calls, "tailscale down") || !hasCall(r.svc.Calls, "disable tailscaled.service") {
		t.Errorf("disable: run=%v svc=%v", r.run.Calls, r.svc.Calls)
	}
}

func TestTailscaleAdoptsRunningDaemon(t *testing.T) {
	r := newRig()
	r.svc.States[TailscaleUnit] = UnitState{LoadState: "loaded", ActiveState: "active", UnitFileState: "enabled"}
	r.run.Out["tailscale status --json --peers=false"] = `{"BackendState":"Running","Self":{"DNSName":"nuc.ts.net."}}`
	a := NewTailscale(r.env)
	AdoptAll(context.Background(), []config.Section{a})
	if !a.Settings().Enabled {
		t.Fatal("a running tailscaled was not adopted as enabled")
	}
	// The store saved the adopted defaults; loading them at the next start
	// must neither turn Tailscale off nor reset it with `tailscale up`.
	b, _ := json.Marshal(a.Settings())
	set(t, a, string(b))
	for _, c := range r.run.Calls {
		if strings.HasPrefix(c, "tailscale up") || c == "tailscale down" {
			t.Errorf("unexpected %q", c)
		}
	}
	for _, c := range r.svc.Calls {
		if strings.HasPrefix(c, "disable") || strings.HasPrefix(c, "stop") || strings.HasPrefix(c, "restart") {
			t.Errorf("unexpected service call %q", c)
		}
	}
}

func TestTailscaleLoginLink(t *testing.T) {
	r := newRig()
	up := "tailscale up --reset --timeout=5s --accept-routes=false --hostname=room1"
	r.run.Err[up] = errors.New("timeout waiting for Tailscale service to enter a Running state")
	r.run.Out["tailscale status --json --peers=false"] = `{"BackendState":"NeedsLogin","AuthURL":"https://login.tailscale.com/a/abc123"}`
	a := NewTailscale(r.env)
	set(t, a, `{"enabled":true,"hostname":"room1"}`)
	if !hasCall(r.run.Calls, up) {
		t.Fatalf("run = %v\nwant %s", r.run.Calls, up)
	}
	r.svc.States[TailscaleUnit] = UnitState{LoadState: "loaded", ActiveState: "active", UnitFileState: "enabled"}
	st := a.Status().(Status)
	if st.Error != "" {
		t.Errorf("error = %q", st.Error)
	}
	if label, u := st.StatusAction(); u != "https://login.tailscale.com/a/abc123" || label == "" {
		t.Errorf("action = %q %q", label, u)
	}
	r.run.Out["tailscale status --json --peers=false"] = `{"BackendState":"Running","AuthURL":"","Self":{"DNSName":"room1.ts.net."}}`
	if _, u := a.Status().(Status).StatusAction(); u != "" {
		t.Errorf("action after login = %q", u)
	}
}

func TestBeszelManagedEnvFileAndRevert(t *testing.T) {
	r := newRig()
	r.svc.States[BeszelUnit] = UnitState{LoadState: "loaded", ActiveState: "active", UnitFileState: "enabled"}
	a := NewBeszel(r.env)
	a.Adopt(context.Background())
	set(t, a, `{"manage_config":true,"key":"ssh-ed25519 AAAAkey","token":"tok"}`)
	env := string(r.fs.Files["/var/lib/roomnode/addons/beszel/beszel-agent.env"])
	if env != "# Generated by roomnode. Do not edit.\nKEY=\"ssh-ed25519 AAAAkey\"\nLISTEN=45876\nTOKEN=\"tok\"\n" {
		t.Errorf("env = %q", env)
	}
	if !hasCall(r.svc.Calls, "restart beszel-agent.service") {
		t.Errorf("calls = %v", r.svc.Calls)
	}
	// Turning management off removes the drop-in so the original unit config is back.
	r.svc.Reset()
	set(t, a, `{"manage_config":false}`)
	if _, ok := r.fs.Files["/run/systemd/system/beszel-agent.service.d/roomnode.conf"]; ok {
		t.Error("drop-in left behind")
	}
	if want := []string{"daemon-reload", "restart beszel-agent.service"}; !slices.Equal(r.svc.Calls, want) {
		t.Errorf("calls = %v, want %v", r.svc.Calls, want)
	}
}

func TestBeszelReadsInExistingSettings(t *testing.T) {
	r := newRig()
	r.svc.States[BeszelUnit] = UnitState{LoadState: "loaded", ActiveState: "active", UnitFileState: "enabled"}
	r.unitEnv = ParseUnitEnv(`PORT=45876 "KEY=ssh-ed25519 AAAAold" TOKEN=tok HUB_URL=https://hub.example`)
	a := NewBeszel(r.env)
	a.Adopt(context.Background())
	set(t, a, `{"enabled":true,"manage_config":false,"port":45876}`)
	got := a.Get().(BeszelSettings)
	if got.Key != "ssh-ed25519 AAAAold" || got.Token != "tok" || got.HubURL != "https://hub.example" || got.ManageConfig {
		t.Fatalf("after load: %+v", got)
	}
	if _, ok := r.fs.Files["/var/lib/roomnode/addons/beszel/beszel-agent.env"]; ok || hasCall(r.svc.Calls, "restart beszel-agent.service") {
		t.Fatalf("existing setup touched: %v", r.svc.Calls)
	}
	set(t, a, `{"enabled":true,"manage_config":false,"port":45876,"key":"ssh-ed25519 AAAAnew","token":"********","hub_url":"https://hub.example"}`)
	env := string(r.fs.Files["/var/lib/roomnode/addons/beszel/beszel-agent.env"])
	if !strings.Contains(env, `KEY="ssh-ed25519 AAAAnew"`) || !strings.Contains(env, `TOKEN="tok"`) {
		t.Fatalf("env = %q", env)
	}
}

func TestParseUnitEnv(t *testing.T) {
	m := ParseUnitEnv(`PORT=45876 "KEY=ssh-ed25519 AAAA x" TOKEN=a-b HUB_URL=https://h` + "\n")
	if m["PORT"] != "45876" || m["KEY"] != "ssh-ed25519 AAAA x" || m["TOKEN"] != "a-b" || m["HUB_URL"] != "https://h" {
		t.Fatalf("%v", m)
	}
}

func TestAllSectionsHaveFieldsAndUniqueNames(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range All(newRig().env) {
		if seen[s.Name()] {
			t.Errorf("duplicate %s", s.Name())
		}
		seen[s.Name()] = true
		sch, ok := s.(config.Schema)
		if !ok || len(sch.Fields()) == 0 {
			t.Errorf("%s has no schema fields", s.Name())
		}
	}
	if len(seen) != 10 {
		t.Errorf("got %d sections", len(seen))
	}
}

// The helper accepts the Satellite file roomnode writes when no Companion
// address is set (Companion connects to the device instead), and still
// rejects a file roomnode wouldn't write.
func TestCheckSatelliteConfigWithoutHost(t *testing.T) {
	old := hostname
	hostname = func() (string, error) { return "room-101", nil }
	defer func() { hostname = old }()
	key := "satellite/" + satelliteConfigFile
	if err := checkGeneratedConfig(key, satelliteConfig(SatelliteSettings{})); err != nil {
		t.Fatalf("no-host file rejected: %v", err)
	}
	if err := checkGeneratedConfig(key, satelliteConfig(SatelliteSettings{Host: "10.0.0.5", Port: 16622})); err != nil {
		t.Fatalf("file with host rejected: %v", err)
	}
	if err := checkGeneratedConfig(key, []byte(`{"remoteIp":"10.0.0.5","remotePort":0}`+"\n")); err == nil {
		t.Fatal("host without a valid port accepted")
	}
}

// Companion and Satellite run as throwaway users with no home folder; Node
// needs one (os.homedir), so the units give them their state directory.
func TestDownloadedUnitsSetHome(t *testing.T) {
	if u := satelliteUnit("/x/satellite"); !strings.Contains(u, "Environment=HOME=%S/roomnode-satellite\n") {
		t.Errorf("satellite unit:\n%s", u)
	}
	if u := companionUnit(CompanionSettings{AdminPort: 8000, AdminAddress: "0.0.0.0"}, "/x/companion/current"); !strings.Contains(u, "Environment=HOME=%S/roomnode-companion\n") {
		t.Errorf("companion unit:\n%s", u)
	}
}

// Subnet routes and the exit node go to tailscale up, and turn on packet
// forwarding, which goes off again when they're turned off.
func TestTailscaleRoutesAndExitNode(t *testing.T) {
	old := LocalNetworks
	LocalNetworks = func() []LocalNetwork { return []LocalNetwork{{Net: "10.0.42.0/24", Port: "eno1"}} }
	t.Cleanup(func() { LocalNetworks = old })
	r := newRig()
	a := NewTailscale(r.env)
	// On with no networks picked: this device's networks.
	set(t, a, `{"enabled":true,"auth_key":"tskey-auth-abc","subnet_router":true,"exit_node":true}`)
	if !hasCall(r.run.Calls, "sysctl -w net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1") {
		t.Errorf("no forwarding: %v", r.run.Calls)
	}
	var up string
	for _, c := range r.run.Calls {
		if strings.HasPrefix(c, "tailscale up") {
			up = c
		}
	}
	if !strings.Contains(up, "--advertise-routes=10.0.42.0/24") || !strings.Contains(up, "--advertise-exit-node") {
		t.Errorf("up = %q", up)
	}
	r.run.Calls = nil
	set(t, a, `{"enabled":true,"auth_key":"tskey-auth-abc","subnet_router":true,"routes":["192.168.10.9/24","10.0.42.0/24","192.168.10.0/24"],"exit_node":false}`)
	if v := a.Get().(TailscaleSettings); strings.Join(v.Routes, ",") != "192.168.10.0/24,10.0.42.0/24" {
		t.Errorf("routes = %v", v.Routes)
	}
	if !hasCall(r.run.Calls, "tailscale up --reset --timeout=60s --accept-routes=false --advertise-routes=192.168.10.0/24,10.0.42.0/24 --auth-key=file:/var/lib/roomnode/addons/tailscale/authkey") {
		t.Errorf("custom: %v", r.run.Calls)
	}
	// Off keeps the networks for next time but stops routing.
	r.run.Calls = nil
	set(t, a, `{"enabled":true,"auth_key":"tskey-auth-abc","subnet_router":false,"exit_node":false}`)
	if !hasCall(r.run.Calls, "sysctl -w net.ipv4.ip_forward=0 net.ipv6.conf.all.forwarding=0") {
		t.Errorf("forwarding not turned off: %v", r.run.Calls)
	}
	for _, c := range r.run.Calls {
		if strings.Contains(c, "advertise-routes") {
			t.Errorf("still routing: %s", c)
		}
	}
	// The earlier build's choices read as on.
	set(t, a, `{"subnet_router":"custom","routes":"172.16.0.0/16"}`)
	if v := a.Get().(TailscaleSettings); !v.SubnetRouter {
		t.Error(`"custom" not read as on`)
	}
	for _, bad := range []string{`{"subnet_router":true,"routes":["0.0.0.0/0"]}`, `{"subnet_router":true,"routes":["nope"]}`, `{"subnet_router":5}`} {
		if err := a.Set(json.RawMessage(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}
