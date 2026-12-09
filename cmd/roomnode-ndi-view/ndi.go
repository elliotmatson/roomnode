package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/ebitengine/purego"
)

// The NDI SDK's C structs (Processing.NDI.Recv.h, Processing.NDI.structs.h),
// laid out as on 64-bit Linux. Go aligns these fields the same way C does.

type ndiSource struct {
	name *byte // p_ndi_name
	url  *byte // p_url_address
}

type ndiRecvCreate struct {
	src         ndiSource
	colorFormat int32 // NDIlib_recv_color_format_e
	bandwidth   int32 // NDIlib_recv_bandwidth_e
	allowFields bool
	recvName    *byte
}

type ndiVideoFrame struct {
	xres, yres int32
	fourCC     uint32
	frN, frD   int32
	aspect     float32
	formatType int32
	timecode   int64
	data       *byte
	stride     int32 // line_stride_in_bytes
	metadata   *byte
	timestamp  int64
}

type ndiAudioFrame struct { // NDIlib_audio_frame_v3_t
	sampleRate, channels, samples int32
	timecode                      int64
	fourCC                        uint32
	data                          *byte
	stride                        int32 // channel_stride_in_bytes
	metadata                      *byte
	timestamp                     int64
}

const (
	colorUYVYBGRA   = 1   // NDIlib_recv_color_format_UYVY_BGRA
	bandwidthHigh   = 100 // NDIlib_recv_bandwidth_highest
	frameNone       = 0
	frameVideo      = 1
	frameAudio      = 2
	frameError      = 4
	frameStatusChng = 100
)

func fourcc(s string) uint32 {
	return uint32(s[0]) | uint32(s[1])<<8 | uint32(s[2])<<16 | uint32(s[3])<<24
}

var fourccFLTP = fourcc("FLTp")

// videoFormat maps an NDI FourCC to a GStreamer raw video format and its
// bytes per pixel.
func videoFormat(cc uint32) (string, int, bool) {
	switch cc {
	case fourcc("UYVY"):
		return "UYVY", 2, true
	case fourcc("BGRA"):
		return "BGRA", 4, true
	case fourcc("BGRX"):
		return "BGRx", 4, true
	case fourcc("RGBA"):
		return "RGBA", 4, true
	case fourcc("RGBX"):
		return "RGBx", 4, true
	}
	return "", 0, false
}

// lib is the loaded NDI runtime.
type lib struct {
	initialize  func() bool
	recvCreate  func(*ndiRecvCreate) uintptr
	recvCapture func(recv uintptr, v *ndiVideoFrame, a *ndiAudioFrame, meta uintptr, timeoutMS uint32) int32
	recvFreeV   func(recv uintptr, v *ndiVideoFrame)
	recvFreeA   func(recv uintptr, a *ndiAudioFrame)
	recvDestroy func(recv uintptr)
	recvConns   func(recv uintptr) int32 // NDIlib_recv_get_no_connections
}

// findLib returns the newest libndi.so.N in dir.
func findLib(dir string) (string, error) {
	m, _ := filepath.Glob(filepath.Join(dir, "libndi.so*"))
	if len(m) == 0 {
		return "", fmt.Errorf("NDI's software is not installed (no libndi.so in %s): accept NDI's license on the dashboard's NDI page", dir)
	}
	sort.Slice(m, func(i, j int) bool { return versionLess(m[j], m[i]) })
	return m[0], nil
}

// versionLess orders libndi.so < libndi.so.6 < libndi.so.6.1.1.
func versionLess(a, b string) bool {
	va := strings.Split(strings.TrimPrefix(filepath.Base(a), "libndi.so"), ".")
	vb := strings.Split(strings.TrimPrefix(filepath.Base(b), "libndi.so"), ".")
	for i := 0; i < len(va) || i < len(vb); i++ {
		if i >= len(va) {
			return true
		}
		if i >= len(vb) {
			return false
		}
		x, _ := strconv.Atoi(va[i])
		y, _ := strconv.Atoi(vb[i])
		if x != y {
			return x < y
		}
	}
	return false
}

func loadLib(path string) (*lib, error) {
	h, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", path, err)
	}
	l := &lib{}
	for name, fn := range map[string]any{
		"NDIlib_initialize":              &l.initialize,
		"NDIlib_recv_create_v3":          &l.recvCreate,
		"NDIlib_recv_capture_v3":         &l.recvCapture,
		"NDIlib_recv_free_video_v2":      &l.recvFreeV,
		"NDIlib_recv_free_audio_v3":      &l.recvFreeA,
		"NDIlib_recv_destroy":            &l.recvDestroy,
		"NDIlib_recv_get_no_connections": &l.recvConns,
	} {
		if _, err := purego.Dlsym(h, name); err != nil {
			return nil, fmt.Errorf("%s: %s missing (NDI 5 or newer needed): %w", path, name, err)
		}
		purego.RegisterLibFunc(fn, h, name)
	}
	if !l.initialize() {
		return nil, errors.New("NDI could not start: this processor may not be supported")
	}
	return l, nil
}

// cstr returns a NUL-terminated copy of s. Keep the slice alive while C
// uses the pointer.
func cstr(s string) []byte { return append([]byte(s), 0) }
