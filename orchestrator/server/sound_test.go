package server

import (
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// A room's sound shows on its page, and a missing output is flagged in the
// fleet list.
func TestRoomSound(t *testing.T) {
	h := newHarness(t)
	er := h.enroll(h.token(false))
	hb := func(sound map[string]any) {
		h.do("POST", "/api/v1/device/heartbeat", er.APIKey, map[string]any{"hostname": "nuc-hall", "version": "2.0", "sound": sound}, 200, nil)
	}
	hb(map[string]any{"output": "Built-in Audio: Digital Stereo (HDMI)", "volume": 80, "peak": -18.4, "peak_seconds": 30})
	_, body := h.ui("GET", "/ui/devices/"+er.DeviceID, nil, false)
	if !strings.Contains(body, "<dt>Sound</dt>") || !strings.Contains(body, "Built-in Audio: Digital Stereo (HDMI) · 80% · peak −18 dB") {
		t.Errorf("room page sound: %s", between(body, "<dt>Sound</dt>", "</dd>"))
	}
	_, body = h.ui("GET", "/ui/", nil, false)
	if strings.Contains(body, ">Sound</a>") {
		t.Error("fleet list flags sound that's fine")
	}

	hb(map[string]any{"output": "Built-in Audio: Analog Stereo", "chosen": "AES67 network: Chapel", "missing": true, "volume": 100, "peak": -60, "peak_seconds": 30})
	_, body = h.ui("GET", "/ui/devices/"+er.DeviceID, nil, false)
	if !strings.Contains(body, "AES67 network: Chapel isn&#39;t connected · Built-in Audio: Analog Stereo · 100% · silent") {
		t.Errorf("room page missing output: %s", between(body, "<dt>Sound</dt>", "</dd>"))
	}
	_, body = h.ui("GET", "/ui/", nil, false)
	if !strings.Contains(body, ">Sound</a>") {
		t.Error("fleet list doesn't flag a missing sound output")
	}
}

func between(s, a, b string) string {
	i := strings.Index(s, a)
	if i < 0 {
		return "(no " + a + ")"
	}
	s = s[i:]
	if j := strings.Index(s, b); j >= 0 {
		return s[:j]
	}
	return s
}

func TestSoundView(t *testing.T) {
	p := -0.4
	for _, c := range []struct {
		s          *fleetapi.Sound
		line, prob string
	}{
		{nil, "", ""},
		{&fleetapi.Sound{Output: "HDMI", Volume: 50}, "HDMI · 50%", ""},
		{&fleetapi.Sound{Output: "HDMI", Volume: 100, Peak: &p}, "HDMI · 100% · peak 0 dB", ""},
		{&fleetapi.Sound{Volume: 100}, "No sound output · 100%", "No sound output"},
		{&fleetapi.Sound{Output: "HDMI", Volume: 100, Error: "wpctl: failed"}, "wpctl: failed · HDMI · 100%", "wpctl: failed"},
	} {
		line, _, prob := soundView(c.s)
		if line != c.line || prob != c.prob {
			t.Errorf("soundView(%+v) = %q, %q; want %q, %q", c.s, line, prob, c.line, c.prob)
		}
	}
}
