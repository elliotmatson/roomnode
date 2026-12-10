package addons

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

var errFake = errors.New("exit status 1")

func TestShareCommands(t *testing.T) {
	tg := shareTargets{Dashboard: 80, Companion: 8000, Hub: BeszelHubPort, Kuma: UptimeKumaPort}
	next := TailscaleSettings{ShareDashboard: ShareTailnet, ShareCompanion: SharePublic, ShareBeszelHub: ShareTailnet, ShareKuma: ShareTailnet}
	cleanup, cmds := shareCommands(TailscaleSettings{}, next, tg)
	if len(cleanup) != 0 {
		t.Fatalf("cleanup = %v", cleanup)
	}
	want := []string{
		"serve reset",
		"serve --bg --https=443 http://127.0.0.1:80",
		"funnel --bg --https=8443 http://127.0.0.1:8000",
		"serve --bg --https=10000 http://127.0.0.1:8090",
		"serve --bg --https=3443 http://127.0.0.1:3001",
	}
	var got []string
	for _, c := range cmds {
		got = append(got, strings.Join(c, " "))
		if !checkTailscaleServe(c) {
			t.Errorf("helper refuses %q", c)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}

	// The hub as a Service; then dropping it turns the old service off.
	svc := next
	svc.HubService = "beszel"
	svc.ShareKuma = ShareOff
	_, cmds = shareCommands(next, svc, tg)
	if last := strings.Join(cmds[len(cmds)-1], " "); last != "serve --service=svc:beszel --https=443 http://127.0.0.1:8090" {
		t.Fatalf("service command = %q", last)
	}
	cleanup, _ = shareCommands(svc, next, tg)
	if len(cleanup) != 1 || strings.Join(cleanup[0], " ") != "serve --service=svc:beszel --https=443 off" || !checkTailscaleServe(cleanup[0]) {
		t.Fatalf("cleanup = %v", cleanup)
	}

	if u := (shareRule{port: 8443}).url("room-101.tn.ts.net."); u != "https://room-101.tn.ts.net:8443/" {
		t.Errorf("url = %q", u)
	}
	if u := (shareRule{service: "beszel", port: 443}).url("room-101.tn.ts.net."); u != "https://beszel.tn.ts.net/" {
		t.Errorf("service url = %q", u)
	}
}

func TestCheckTailscaleServeRefuses(t *testing.T) {
	for _, c := range [][]string{
		{"serve", "--bg", "--https=22", "http://127.0.0.1:80"},
		{"funnel", "--bg", "--https=443", "http://10.0.0.5:80"},
		{"serve", "--bg", "--https=443", "file:///etc/shadow"},
		{"serve", "--bg", "--https=443", "http://127.0.0.1:80/../x"},
		{"serve", "--service=svc:Bad_Name", "--https=443", "off"},
		{"funnel", "--service=svc:beszel", "--https=443", "http://127.0.0.1:8090"},
		{"serve", "--bg", "--set-path=/x", "http://127.0.0.1:80"},
		{"funnel", "reset"},
		{"funnel", "--bg", "--https=3443", "http://127.0.0.1:3001"},
	} {
		if checkTailscaleServe(c) {
			t.Errorf("allowed %q", c)
		}
	}
}

func TestTailscaleSharingApply(t *testing.T) {
	r := newRig()
	r.env.DashboardPort = 80
	r.run.Out["tailscale status --json --peers=false"] = `{"BackendState":"Running","Self":{"DNSName":"room1.tn.ts.net."}}`
	a := NewTailscale(r.env)
	set(t, a, `{"enabled":true,"hostname":"room1"}`)
	r.run.Calls = nil
	set(t, a, `{"enabled":true,"hostname":"room1","share_dashboard":"tailnet"}`)
	for _, c := range r.run.Calls {
		if strings.HasPrefix(c, "tailscale up") {
			t.Errorf("changing sharing alone ran %q", c)
		}
	}
	if !hasCall(r.run.Calls, "tailscale serve reset") || !hasCall(r.run.Calls, "tailscale serve --bg --https=443 http://127.0.0.1:80") {
		t.Fatalf("calls = %q", r.run.Calls)
	}
	st := a.Status().(Status)
	x, _ := st.Extra.(tailscaleExtra)
	if len(x.Shared) != 1 || x.Shared[0].URL != "https://room1.tn.ts.net/" {
		t.Fatalf("shared = %+v", x.Shared)
	}

	// A failing serve command is shown in the status; the save still works.
	r.run.Err["tailscale serve --bg --https=443 http://127.0.0.1:80"] = errFake
	set(t, a, `{"enabled":true,"hostname":"room1","share_dashboard":"public"}`)
	if !hasCall(r.run.Calls, "tailscale funnel --bg --https=443 http://127.0.0.1:80") {
		t.Fatalf("calls = %q", r.run.Calls)
	}
	r.run.Err["tailscale funnel --bg --https=443 http://127.0.0.1:80"] = errFake
	set(t, a, `{"enabled":true,"hostname":"room1","share_dashboard":"public","share_companion":"tailnet"}`)
	if x, _ := a.Status().(Status).Extra.(tailscaleExtra); !strings.Contains(x.ShareError, "funnel") {
		t.Fatalf("share error = %q", x.ShareError)
	}

	for _, bad := range []string{`{"share_dashboard":"everyone"}`, `{"hub_service":"Bad Name"}`, `{"share_beszel_hub":"public","hub_service":"beszel"}`} {
		if err := a.Set([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestBeszelHubTurnsUnitOn(t *testing.T) {
	r := newRig()
	r.svc.States[BeszelHubUnit] = UnitState{LoadState: "loaded", ActiveState: "inactive", UnitFileState: "disabled"}
	a := NewBeszelHub(r.env)
	set(t, a, `{"enabled":true}`)
	if !hasCall(r.svc.Calls, "enable beszel-hub.service") {
		t.Fatalf("calls = %q", r.svc.Calls)
	}
	if label, u := a.Status().(Status).StatusAction(); u != ":8090/" || label != "Open Beszel" {
		t.Fatalf("action = %q %q", label, u)
	}
}

func TestUptimeKumaTurnsUnitOn(t *testing.T) {
	r := newRig()
	r.svc.States[UptimeKumaUnit] = UnitState{LoadState: "loaded", ActiveState: "inactive", UnitFileState: "disabled"}
	a := NewUptimeKuma(r.env)
	set(t, a, `{"enabled":true}`)
	if !hasCall(r.svc.Calls, "enable uptime-kuma.service") {
		t.Fatalf("calls = %q", r.svc.Calls)
	}
	if label, u := a.Status().(Status).StatusAction(); u != ":3001/" || label != "Open Uptime Kuma" {
		t.Fatalf("action = %q %q", label, u)
	}
}

func TestUptimeKumaShareIsTailnetOnly(t *testing.T) {
	a := NewTailscale(newRig().env)
	if err := a.Set(json.RawMessage(`{"share_uptime_kuma":"public"}`)); err == nil {
		t.Fatal("public Uptime Kuma share accepted")
	}
}
