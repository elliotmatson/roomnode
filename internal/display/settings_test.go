package display

import (
	"encoding/json"
	"strings"
	"testing"
)

func setMediaRoot(t *testing.T, dir string) {
	t.Helper()
	old := MediaRoot
	MediaRoot = dir
	t.Cleanup(func() { MediaRoot = old })
}

func TestSettingsRefuseUnsafeValues(t *testing.T) {
	setMediaRoot(t, "/var/lib/roomnode")
	bad := []string{
		`{"output":"HDMI-A-1; exec /bin/sh"}`,
		`{"output":"HDMI-A-1\nexec x"}`,
		`{"web_url":"file:///var/lib/roomnode/config.json"}`,
		`{"web_url":"javascript:alert(1)"}`,
		`{"web_url":"https://"}`,
		`{"slides_dir":"/etc"}`,
		`{"slides_dir":"/var/lib/roomnode/../../etc"}`,
		`{"slides_dir":"relative"}`,
		`{"idle_logo":"/var/lib/roomnode/config.json"}`,
		`{"idle_logo":"/etc/shadow.png"}`,
		`{"idle_logo":"/var/lib/roomnodeX/logo.png"}`,
	}
	for _, js := range bad {
		if _, err := parseSettings(json.RawMessage(js)); err == nil {
			t.Errorf("%s accepted", js)
		}
	}
	good := `{"output":"HDMI-A-1","web_url":"https://example.com/x?y=1","slides_dir":"/var/lib/roomnode/slides","idle_logo":"/var/lib/roomnode/logo.PNG"}`
	if _, err := parseSettings(json.RawMessage(good)); err != nil {
		t.Fatal(err)
	}
	// Program paths are no longer settings: old files still load, and the
	// values are ignored rather than run.
	s, err := parseSettings(json.RawMessage(`{"chromium_path":"/bin/sh","uxplay_path":"/tmp/x","ndi_viewer_cmd":"/bin/sh -c id"}`))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(s); strings.Contains(string(b), "/bin/sh") {
		t.Fatalf("program path kept: %s", b)
	}
	for _, f := range (&Manager{}).Fields() {
		if f.Key == "chromium_path" || f.Key == "uxplay_path" || f.Key == "ndi_viewer_cmd" {
			t.Errorf("%s is still on the dashboard", f.Key)
		}
	}
}
