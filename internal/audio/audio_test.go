package audio

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// dump builds pw-dump output: one card with an analog profile and an
// HDMI profile (active: activeProfile), its sink when a profile is on,
// a network sink and the default metadata.
func dump(activeProfile int, hdmiAvailable string, defaultSink string) []byte {
	// As pw-dump 1.4 writes it: each class a struct of its own.
	sinkClasses := []any{1, []any{"Audio/Sink", 1, "card.profile.devices", []int{1}}}
	objs := []any{
		map[string]any{"id": 0, "type": "PipeWire:Interface:Core", "info": map[string]any{"props": map[string]any{}}},
		map[string]any{"id": 40, "type": "PipeWire:Interface:Device", "info": map[string]any{
			"props": map[string]any{"media.class": "Audio/Device", "device.name": "alsa_card.pci-0000_00_1b.0", "device.description": "Built-in Audio"},
			"params": map[string]any{
				"EnumProfile": []any{
					map[string]any{"index": 0, "name": "off", "description": "Off", "available": "yes", "classes": []any{0}},
					map[string]any{"index": 1, "name": "output:analog-stereo+input:analog-stereo", "description": "Analog Stereo Duplex", "available": "yes",
						"classes": []any{2, "Audio/Sink", 1, []any{}, "Audio/Source", 1, []any{}}},
					map[string]any{"index": 2, "name": "output:hdmi-stereo", "description": "Digital Stereo (HDMI) Output", "available": hdmiAvailable, "classes": sinkClasses},
					map[string]any{"index": 3, "name": "input:analog-stereo", "description": "Analog Stereo Input", "available": "yes",
						"classes": []any{1, "Audio/Source", 1, []any{}}},
				},
				"Profile": []any{map[string]any{"index": activeProfile, "name": "x"}},
			}}},
		map[string]any{"id": 77, "type": "PipeWire:Interface:Node", "info": map[string]any{"props": map[string]any{
			"media.class": "Audio/Sink", "node.name": "rtp-sink", "node.description": "AES67 network"}}},
		map[string]any{"id": 31, "type": "PipeWire:Interface:Metadata", "props": map[string]any{"metadata.name": "default"},
			"metadata": []any{map[string]any{"subject": 0, "key": "default.audio.sink", "type": "Spa:String:JSON", "value": map[string]any{"name": defaultSink}}}},
	}
	sink := map[int]string{1: "alsa_output.pci-0000_00_1b.0.analog-stereo", 2: "alsa_output.pci-0000_00_1b.0.hdmi-stereo"}[activeProfile]
	if sink != "" {
		objs = append(objs, map[string]any{"id": 50 + activeProfile, "type": "PipeWire:Interface:Node", "info": map[string]any{"props": map[string]any{
			"media.class": "Audio/Sink", "node.name": sink, "node.description": "Built-in Audio", "device.id": 40}}})
	}
	b, _ := json.Marshal(objs)
	return b
}

type fakePW struct {
	active  int
	hdmi    string
	def     string
	cmds    []string
	failRun bool
}

func (f *fakePW) run(_ context.Context, name string, args ...string) ([]byte, error) {
	if f.failRun {
		return nil, fmt.Errorf("pw-dump: no PipeWire")
	}
	if name == "pw-dump" {
		return dump(f.active, f.hdmi, f.def), nil
	}
	f.cmds = append(f.cmds, name+" "+strings.Join(args, " "))
	switch {
	case name == "wpctl" && args[0] == "set-profile":
		fmt.Sscan(args[2], &f.active)
	case name == "wpctl" && args[0] == "set-default":
		f.def = map[string]string{"51": "alsa_output.pci-0000_00_1b.0.analog-stereo", "52": "alsa_output.pci-0000_00_1b.0.hdmi-stereo", "77": "rtp-sink"}[args[1]]
	}
	return nil, nil
}

func TestOutputs(t *testing.T) {
	f := &fakePW{active: 1, hdmi: "yes", def: "alsa_output.pci-0000_00_1b.0.analog-stereo"}
	m := New(nil)
	m.Run = f.run
	m.Sync(context.Background())
	var got []string
	for _, o := range m.Outputs() {
		got = append(got, fmt.Sprintf("%s|%s|%v", o.Key, o.Label, o.Current))
	}
	want := []string{
		"profile:alsa_card.pci-0000_00_1b.0/output:analog-stereo+input:analog-stereo|Built-in Audio: Analog Stereo Duplex|true",
		"profile:alsa_card.pci-0000_00_1b.0/output:hdmi-stereo|Built-in Audio: Digital Stereo (HDMI)|false",
		"sink:rtp-sink|AES67 network|false",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("outputs:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Automatic: only the volume is set (100%).
	if strings.Join(f.cmds, ";") != "wpctl set-volume @DEFAULT_AUDIO_SINK@ 1.00" {
		t.Errorf("commands %q", f.cmds)
	}

	// HDMI unplugged: not offered.
	f.hdmi = "no"
	m.Sync(context.Background())
	for _, o := range m.Outputs() {
		if strings.Contains(o.Key, "hdmi") {
			t.Error("an unavailable output is offered")
		}
	}
}

func TestChooseHDMI(t *testing.T) {
	f := &fakePW{active: 1, hdmi: "yes", def: "alsa_output.pci-0000_00_1b.0.analog-stereo"}
	m := New(nil)
	m.Run = f.run
	m.Set("profile:alsa_card.pci-0000_00_1b.0/output:hdmi-stereo", 60)
	m.Sync(context.Background())
	want := "wpctl set-profile 40 2;wpctl set-default 52;wpctl set-volume @DEFAULT_AUDIO_SINK@ 0.60"
	if got := strings.Join(f.cmds, ";"); got != want {
		t.Fatalf("commands\n got %s\nwant %s", got, want)
	}
	if st := m.Status(); st.Error != "" || !st.Outputs[1].Current {
		t.Fatalf("status %+v", st)
	}
	// Already there: only the volume again.
	f.cmds = nil
	m.Sync(context.Background())
	if got := strings.Join(f.cmds, ";"); got != "wpctl set-volume @DEFAULT_AUDIO_SINK@ 0.60" {
		t.Fatalf("second sync ran %s", got)
	}
}

func TestChooseNetworkSink(t *testing.T) {
	f := &fakePW{active: 2, hdmi: "yes", def: "alsa_output.pci-0000_00_1b.0.hdmi-stereo"}
	m := New(nil)
	m.Run = f.run
	m.Set("sink:rtp-sink", 100)
	m.Sync(context.Background())
	if f.def != "rtp-sink" || f.active != 2 {
		t.Fatalf("default %q, profile %d", f.def, f.active)
	}
}

func TestErrors(t *testing.T) {
	f := &fakePW{active: 1, hdmi: "no", def: "x"}
	m := New(nil)
	m.Run = f.run
	m.Set("profile:alsa_card.pci-0000_00_1b.0/output:hdmi-stereo", 100)
	m.Sync(context.Background())
	if e := m.Status().Error; !strings.Contains(e, "Digital Stereo (HDMI) isn't available on Built-in Audio") {
		t.Errorf("error %q", e)
	}
	m.Set("sink:gone", 100)
	m.Sync(context.Background())
	if e := m.Status().Error; !strings.Contains(e, `sound output "gone" isn't there`) {
		t.Errorf("error %q", e)
	}
	f.failRun = true
	m.Sync(context.Background())
	if e := m.Status().Error; !strings.Contains(e, "no PipeWire") {
		t.Errorf("error %q", e)
	}
}
