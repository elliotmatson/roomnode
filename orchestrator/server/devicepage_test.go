package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// A room's page: Identify follows the capability and asks for 15 s, a room
// without a screen says so instead of a preview, and the page uses plain
// words for sources, services and versions.
func TestDevicePageIdentifyAndNoScreen(t *testing.T) {
	h := newHarness(t)
	er := h.enroll(h.token(false))
	hb := func(body map[string]any) {
		h.do("POST", "/api/v1/device/heartbeat", er.APIKey, body, 200, nil)
	}
	hb(map[string]any{
		"hostname": "nuc-hall", "version": "2.0", "arch": "arm64", "os_version": "7.1", "display": "none",
		"capabilities": []string{"identify", "select_source", "preview"},
		"ips":          []string{"192.168.1.20", "100.70.1.2", "fe80::1"},
		"sources":      []map[string]string{{"name": "Phone", "kind": "airplay"}, {"name": "Cam", "kind": "ndi"}},
		"addons":       map[string]string{"beszel": "error: systemctl disable --now -- beszel-agent.service", "tailscale": "running", "nut": "stopped"},
		"config_error": "display: rotation must be 0/90/180/270",
	})

	resp, body := h.ui("GET", "/ui/devices/"+er.DeviceID, nil, false)
	if resp.StatusCode != 200 {
		t.Fatalf("device page: %d %s", resp.StatusCode, body)
	}
	for _, want := range []string{
		"No screen connected", "Identify</button>", "for 15 seconds",
		"Phones and Macs", "NDI video", "Stopped with an error", "Technical details", "Beszel agent",
		`href="http://192.168.1.20/"`, "100.70.1.2 (Tailscale)", ">7.1 <", "roomnode 2.0",
		"The room couldn't use its latest settings.", "rotation must be 0/90/180/270",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("device page lacks %q", want)
		}
	}
	if strings.Contains(body, "data-preview=") || strings.Contains(body, "arm64") {
		t.Error("device page offers a preview without a screen, or shows the CPU architecture")
	}
	if strings.Contains(body, `value="identify">`+"\n"+`        <button type="submit" class="secondary" disabled`) {
		t.Error("Identify is disabled for a room that can identify")
	}

	// The button sends identify with {"seconds": 15}.
	resp, body = h.ui("POST", "/ui/devices/"+er.DeviceID+"/command", url.Values{"type": {"identify"}}, true, "Accept", "application/json")
	if resp.StatusCode != 200 || !strings.Contains(body, "isn't connected right now") {
		t.Fatalf("identify: %d %s", resp.StatusCode, body)
	}
	var cmds []commandInfo
	h.do("GET", "/api/v1/devices/"+er.DeviceID+"/commands", h.admin, nil, 200, &cmds)
	if len(cmds) != 1 || cmds[0].Type != "identify" || string(cmds[0].Args) != `{"seconds":15}` {
		t.Fatalf("queued = %+v", cmds)
	}
	// The API checks identify's arguments.
	for _, bad := range []string{`{"seconds":-1}`, `{"seconds":500}`, `{"seconds":"x"}`, `{"secs":5}`} {
		h.do("POST", "/api/v1/devices/"+er.DeviceID+"/commands", h.admin, map[string]any{"type": "identify", "args": json.RawMessage(bad)}, 400, nil)
	}
	h.do("POST", "/api/v1/devices/"+er.DeviceID+"/commands", h.admin, map[string]any{"type": "identify"}, 201, nil)
	h.do("POST", "/api/v1/devices/"+er.DeviceID+"/commands", h.admin, map[string]any{"type": "identify", "args": map[string]int{"seconds": 30}}, 201, nil)

	// Without the capability the button is there but greyed out; with a
	// screen the preview comes back.
	hb(map[string]any{"hostname": "nuc-hall", "version": "2.0", "display": "ok", "capabilities": []string{"preview"}})
	_, body = h.ui("GET", "/ui/devices/"+er.DeviceID, nil, false)
	if !strings.Contains(body, `class="secondary" disabled title=`) || !strings.Contains(body, "can't do that yet") {
		t.Errorf("identify not greyed out without the capability")
	}
	if strings.Contains(body, "No screen connected") || !strings.Contains(body, "data-preview=") {
		t.Errorf("screen state not updated")
	}
}

// Rooms that can't install an image show as skipped on the releases page.
func TestReleasesPageSkipped(t *testing.T) {
	h := newHarness(t)
	var rel release
	h.do("POST", "/api/v1/releases", h.admin, release{Version: "2.0", BundleURL: "https://x/b"}, 201, &rel)
	img, plain := h.enroll(h.token(false)), h.enroll(h.token(false))
	h.do("POST", "/api/v1/device/heartbeat", plain.APIKey, map[string]any{"hostname": "laptop-dev", "version": "1.0"}, 200, nil)

	resp, _ := h.ui("POST", "/ui/rollouts", url.Values{"release_id": {itoa(rel.ID)}, "plan": {"all"}, "failure_threshold": {"20"}}, true)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("start: %d", resp.StatusCode)
	}
	var ros []rollout
	h.do("GET", "/api/v1/rollouts", h.admin, nil, 200, &ros)
	if len(ros) != 1 || len(ros[0].Stages) != 1 || ros[0].Stages[0] != 100 {
		t.Fatalf("all at once: %+v", ros)
	}
	h.do("POST", "/api/v1/device/heartbeat", plain.APIKey, map[string]any{"hostname": "laptop-dev", "version": "1.0"}, 200, nil)
	var u fleetapi.HeartbeatResponse
	h.do("POST", "/api/v1/device/heartbeat", img.APIKey, map[string]any{"hostname": "nuc", "version": "1.0", "capabilities": []string{"os_update"}}, 200, &u)
	if u.Update == nil {
		t.Fatal("image install not offered the update")
	}

	_, body := h.ui("GET", "/ui/releases", nil, false)
	for _, want := range []string{"0 of 2 rooms updated", "1 updating now", "1 room can't update (not an image install)", "laptop-dev: " + strings.ReplaceAll(skippedText, "'", "&#39;"),
		"Download link for the update file", "Checksum (optional)", "A few rooms first, then the rest (recommended)", "Pause if more than", "data-confirm-rollout", "Every room (2)"} {
		if !strings.Contains(body, want) {
			t.Errorf("releases page lacks %q", want)
		}
	}

	// Custom steps still work; bad ones are refused.
	resp, _ = h.ui("POST", "/ui/rollouts", url.Values{"release_id": {itoa(rel.ID)}, "plan": {"custom"}, "stages": {"50, 10"}}, true)
	if !strings.Contains(resp.Header.Get("Location"), "error=") {
		t.Fatal("bad custom steps accepted")
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

// The Screens page shows each room's source and presentation, and asks
// rooms that can send a picture for one every glanceSeconds.
func TestScreensPage(t *testing.T) {
	h := newHarness(t)
	er := h.enroll(h.token(false))
	h.do("POST", "/api/v1/device/heartbeat", er.APIKey, map[string]any{
		"hostname": "nuc-hall", "version": "2.0", "display": "ok", "current_source": "Presentation",
		"capabilities": []string{"preview"},
		"presentation": map[string]string{"playing": "Lobby", "next": "Worship", "next_at": "2026-12-13T08:00:00-06:00"},
	}, 200, nil)
	if h.srv.hub.previewEvery(er.DeviceID) != 0 {
		t.Fatal("watched before anyone looked")
	}
	resp, body := h.ui("GET", "/ui/screens", nil, false)
	if resp.StatusCode != 200 {
		t.Fatalf("screens: %d", resp.StatusCode)
	}
	for _, want := range []string{"nuc-hall", "Presentation: Lobby", "Next: Worship at Sun 08:00", `data-preview-every="15"`} {
		if !strings.Contains(body, want) {
			t.Errorf("screens page lacks %q", want)
		}
	}
	if got := h.srv.hub.previewEvery(er.DeviceID); got != glanceSeconds {
		t.Fatalf("preview every %d s on the Screens page", got)
	}
	// The room's own page asks for pictures faster.
	h.ui("GET", "/ui/devices/"+er.DeviceID, nil, false)
	if got := h.srv.hub.previewEvery(er.DeviceID); got != previewSeconds {
		t.Fatalf("preview every %d s on the room's page", got)
	}
}

func TestPresentationControlsOnRoomPage(t *testing.T) {
	h := newHarness(t)
	er := h.enroll(h.token(false))
	h.do("POST", "/api/v1/device/heartbeat", er.APIKey, map[string]any{
		"hostname": "nuc-hall", "version": "2.0", "display": "ok", "current_source": "Web",
		"capabilities": []string{"presentation"},
		"presentation": map[string]any{"playing": "Worship", "paused": true, "override": "Worship", "by": "orchestrator", "until": "2026-12-13T10:00:00-06:00"},
	}, 200, nil)
	_, body := h.ui("GET", "/ui/devices/"+er.DeviceID, nil, false)
	for _, want := range []string{`value="resume"`, `value="next"`, `value="schedule"`, "Worship, from orchestrator, until 10:00"} {
		if !strings.Contains(body, want) {
			t.Errorf("room page lacks %q", want)
		}
	}
	_, body = h.ui("GET", "/ui/screens", nil, false)
	if !strings.Contains(body, "Instead of schedule: Worship, from orchestrator, until 10:00") {
		t.Error("Screens tile doesn't show the override")
	}

	c, err := h.srv.EnqueueCommand(context.Background(), er.DeviceID, fleetapi.CmdPresentation, fleetapi.PresentationArgs{Action: "play", ID: "w", Minutes: 60}, "admin")
	if err != nil || cmdLabel(c) != "Play a presentation for 1 hour" {
		t.Fatalf("%v %q", err, cmdLabel(c))
	}
	if _, err := h.srv.EnqueueCommand(context.Background(), er.DeviceID, fleetapi.CmdPresentation, fleetapi.PresentationArgs{Action: "dance"}, "admin"); err == nil {
		t.Fatal("unknown action queued")
	}
}
