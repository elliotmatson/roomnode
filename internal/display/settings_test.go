package display

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/audio"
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

type fakeAudio struct {
	key    string
	volume int
	sets   int
}

func (f *fakeAudio) Set(key string, volume int) { f.key, f.volume = key, volume; f.sets++ }
func (f *fakeAudio) Outputs() []audio.Output {
	return []audio.Output{{Key: "profile:card/output:hdmi-stereo", Label: "Built-in Audio: Digital Stereo (HDMI)"}}
}
func (f *fakeAudio) Status() audio.Status { return audio.Status{Chosen: f.key, Volume: f.volume} }

// The Output page offers the sound outputs, and saving them reaches the
// audio manager.
func TestAudioSettings(t *testing.T) {
	a := &fakeAudio{}
	m := newRigWith(t, "", func(o *Options) { o.Audio = a }).m
	var choices []string
	for _, f := range m.Fields() {
		if f.Key == "audio_output" {
			for _, c := range f.Choices {
				choices = append(choices, c.Value+"="+c.Label)
			}
		}
	}
	if got := strings.Join(choices, "; "); got != "=Automatic; profile:card/output:hdmi-stereo=Built-in Audio: Digital Stereo (HDMI)" {
		t.Fatalf("choices %s", got)
	}
	if err := m.Set(json.RawMessage(`{"audio_output":"profile:card/output:hdmi-stereo","volume":70}`)); err != nil {
		t.Fatal(err)
	}
	if a.key != "profile:card/output:hdmi-stereo" || a.volume != 70 {
		t.Fatalf("audio got %q %d", a.key, a.volume)
	}
	// A setting unrelated to sound doesn't touch it.
	n := a.sets
	if err := m.Set(json.RawMessage(`{"audio_output":"profile:card/output:hdmi-stereo","volume":70,"web_zoom":110}`)); err != nil {
		t.Fatal(err)
	}
	if a.sets != n {
		t.Error("audio set again for a web change")
	}
	// A chosen output that's gone is still listed, as not connected.
	if err := m.Set(json.RawMessage(`{"audio_output":"sink:rtp-sink","volume":70}`)); err != nil {
		t.Fatal(err)
	}
	for _, f := range m.Fields() {
		if f.Key == "audio_output" && f.Choices[len(f.Choices)-1].Label != "Not connected: rtp-sink" {
			t.Errorf("missing output listed as %q", f.Choices[len(f.Choices)-1].Label)
		}
	}
	for _, bad := range []string{`{"volume":101}`, `{"audio_output":"/etc/passwd"}`} {
		if err := m.Set(json.RawMessage(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	// Old configs get full volume.
	if s, _ := parseSettings(json.RawMessage(`{"web_url":""}`)); s.Volume != 100 {
		t.Errorf("volume %d", s.Volume)
	}
}
