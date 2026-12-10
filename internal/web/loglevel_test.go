package web

import "testing"

func TestLogLevel(t *testing.T) {
	for line, want := range map[string]string{
		"libva error: iHD_drv_video.so init failed":     "error",
		"[1287:1287:1209/210952.136821:ERROR:dbus]":     "error",
		"time=x level=WARN msg=retrying":                "warn",
		"time=x level=INFO msg=started":                 "info",
		"[debug] frame 12":                              "debug",
		"panic: runtime error":                          "fatal",
		"Initialized server socket(s) for AirPlay port": "plain",
	} {
		if got := logLevel(line); got != want {
			t.Errorf("logLevel(%q) = %q, want %q", line, got, want)
		}
	}
}
