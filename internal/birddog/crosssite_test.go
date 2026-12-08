package birddog

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/sources"
)

func TestActionsRefuseCrossSite(t *testing.T) {
	reboots := 0
	sw := &fakeSwitcher{}
	mgr := sources.NewManager(sw)
	s := New(Device{HostName: "x"}, mgr, Hooks{Reboot: func() { reboots++ }}, nil)
	h := s.API()
	do := func(method, path string, hdr map[string]string) int {
		req := httptest.NewRequest(method, "http://10.0.0.5:8080"+path, strings.NewReader(`{"sourceName":"Idle"}`))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	// Companion: plain GET, no browser headers.
	if c := do("GET", "/restart", nil); c != 200 {
		t.Fatalf("companion GET: %d", c)
	}
	if c := do("POST", "/restart", nil); c != 200 {
		t.Fatalf("POST: %d", c)
	}
	for _, hdr := range []map[string]string{
		{"Sec-Fetch-Site": "cross-site"},
		{"Sec-Fetch-Site": "same-site"},
		{"Origin": "http://evil.example"},
		{"Origin": "null"},
	} {
		for _, p := range []string{"/reboot", "/restart", "/refresh"} {
			if c := do("GET", p, hdr); c != http.StatusForbidden {
				t.Errorf("GET %s %v: %d", p, hdr, c)
			}
		}
		if c := do("POST", "/connectTo", hdr); c != http.StatusForbidden {
			t.Errorf("POST connectTo %v: %d", hdr, c)
		}
	}
	if c := do("GET", "/restart", map[string]string{"Origin": "http://10.0.0.5:8080", "Sec-Fetch-Site": "same-origin"}); c != 200 {
		t.Fatalf("same origin: %d", c)
	}
}
