package main

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// The structs must match the NDI SDK's C layout on 64-bit Linux.
func TestStructLayout(t *testing.T) {
	if s := unsafe.Sizeof(ndiRecvCreate{}); s != 40 {
		t.Errorf("NDIlib_recv_create_v3_t: %d bytes, want 40", s)
	}
	if s := unsafe.Sizeof(ndiVideoFrame{}); s != 72 {
		t.Errorf("NDIlib_video_frame_v2_t: %d bytes, want 72", s)
	}
	if o := unsafe.Offsetof(ndiVideoFrame{}.data); o != 40 {
		t.Errorf("video p_data at %d, want 40", o)
	}
	if o := unsafe.Offsetof(ndiVideoFrame{}.stride); o != 48 {
		t.Errorf("video stride at %d, want 48", o)
	}
	if s := unsafe.Sizeof(ndiAudioFrame{}); s != 64 {
		t.Errorf("NDIlib_audio_frame_v3_t: %d bytes, want 64", s)
	}
	if o := unsafe.Offsetof(ndiAudioFrame{}.data); o != 32 {
		t.Errorf("audio p_data at %d, want 32", o)
	}
	if o := unsafe.Offsetof(ndiRecvCreate{}.recvName); o != 32 {
		t.Errorf("p_ndi_recv_name at %d, want 32", o)
	}
}

func TestPackRows(t *testing.T) {
	// 2 rows of 3 bytes, 5 bytes apart.
	src := []byte{1, 2, 3, 0, 0, 4, 5, 6, 0, 0}
	if got := packRows(nil, src, 3, 5, 2); string(got) != string([]byte{1, 2, 3, 4, 5, 6}) {
		t.Fatal(got)
	}
	if got := packRows(nil, src[:6], 3, 3, 2); string(got) != string([]byte{1, 2, 3, 0, 0, 4}) {
		t.Fatal(got)
	}
}

func TestInterleave(t *testing.T) {
	f := func(v float32) []byte {
		b := make([]byte, 4)
		binary.LittleEndian.PutUint32(b, math.Float32bits(v))
		return b
	}
	// 2 channels, 2 samples, planes 12 bytes apart (padding after each).
	var src []byte
	src = append(src, f(1)...)
	src = append(src, f(2)...)
	src = append(src, make([]byte, 4)...)
	src = append(src, f(-1)...)
	src = append(src, f(-2)...)
	src = append(src, make([]byte, 4)...)
	out := interleave(src, 2, 2, 12)
	var got []float32
	for i := 0; i < len(out); i += 4 {
		got = append(got, math.Float32frombits(binary.LittleEndian.Uint32(out[i:])))
	}
	if len(got) != 4 || got[0] != 1 || got[1] != -1 || got[2] != 2 || got[3] != -2 {
		t.Fatal(got)
	}
}

func TestFindLib(t *testing.T) {
	dir := t.TempDir()
	if _, err := findLib(dir); err == nil || !strings.Contains(err.Error(), "license") {
		t.Fatal(err)
	}
	for _, n := range []string{"libndi.so", "libndi.so.6", "libndi.so.6.2.1", "libndi.so.6.10.0"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o644)
	}
	got, err := findLib(dir)
	if err != nil || filepath.Base(got) != "libndi.so.6.10.0" {
		t.Fatal(got, err)
	}
}

func TestFormatsAndPipelines(t *testing.T) {
	f, bpp, ok := videoFormat(fourcc("UYVY"))
	if !ok || f != "UYVY" || bpp != 2 {
		t.Fatal(f, bpp, ok)
	}
	if _, _, ok := videoFormat(fourcc("I420")); ok {
		t.Fatal("I420 should be unsupported (we ask for UYVY/BGRA)")
	}
	v := strings.Join(videoArgs("UYVY", 1920, 1080, 30000, 1001), " ")
	for _, want := range []string{"fdsrc fd=0", "format=uyvy width=1920 height=1080 framerate=30000/1001", "leaky=downstream", "waylandsink sync=false"} {
		if !strings.Contains(v, want) {
			t.Errorf("video pipeline lacks %q: %s", want, v)
		}
	}
	if !strings.Contains(strings.Join(videoArgs("BGRx", 2, 2, 0, 0), " "), "framerate=30/1") {
		t.Error("missing frame rate not defaulted")
	}
	a := strings.Join(audioArgs(48000, 2), " ")
	if !strings.Contains(a, "sample-rate=48000 num-channels=2 interleaved=true") {
		t.Error(a)
	}
}

func TestRateMeter(t *testing.T) {
	t0 := time.Now()
	r := rateMeter{start: t0}
	msg := ""
	for i := 1; i <= 150; i++ { // 15 fps for 10 s
		msg = r.frame(t0.Add(time.Duration(i)*time.Second/15), 30, 1)
	}
	if msg != "receiving 15.0 frames a second of 30.0" {
		t.Errorf("slow source: %q", msg)
	}
	r = rateMeter{start: t0}
	for i := 1; i <= 300; i++ {
		msg = r.frame(t0.Add(time.Duration(i)*time.Second/30), 30, 1)
	}
	if msg != "" {
		t.Errorf("healthy source logged %q", msg)
	}
}

func TestCardArgs(t *testing.T) {
	a := strings.Join(cardArgs(`STUDIO-PC (Cam "1")`), " ")
	for _, want := range []string{
		`text="No signal"`,
		`text="Cam \"1\""`,
		`text="STUDIO-PC"`,
		"videotestsrc pattern=solid-color",
		"waylandsink",
	} {
		if !strings.Contains(a, want) {
			t.Errorf("missing %s in %s", want, a)
		}
	}
	if h, n := splitSource("Just a name"); h != "" || n != "Just a name" {
		t.Errorf("split = %q %q", h, n)
	}
	if q := gstQuote(`a\b`); q != `"a\\b"` {
		t.Errorf("quote = %s", q)
	}
}
