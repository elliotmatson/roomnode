package web

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/addons"
	"github.com/elliotmatson/roomnode/internal/presentation"
)

func TestAddonStatusShowsDownloadAndBlocked(t *testing.T) {
	st := addons.Status{
		Enabled: true,
		Unit:    "roomnode-companion.service",
		State:   addons.UnitState{LoadState: "loaded", ActiveState: "inactive"},
		Download: &addons.InstallStatus{
			State: addons.InstallDownloading, Title: "Companion", Version: "5.1.4",
			Done: 25, Total: 100,
		},
	}
	v := friendlyStatus(st)
	if v.Dot != "warn" || v.Text != "Downloading Companion 5.1.4: 25%…" {
		t.Fatalf("downloading: %+v", v)
	}

	st.Download = &addons.InstallStatus{State: addons.InstallFailed, Title: "Companion", Version: "5.1.4", Error: "checksum mismatch"}
	v = friendlyStatus(st)
	if v.Dot != "bad" || !strings.HasPrefix(v.Text, "Couldn't download") || v.Error != "checksum mismatch" {
		t.Fatalf("failed: %+v", v)
	}

	off := addons.Status{Unit: "roomnode-satellite.service", State: addons.UnitState{LoadState: "not-found"},
		Blocked: "Companion is on. Only one can be on: turn the other one off first."}
	v = friendlyStatus(off)
	if v.Text != "Off" {
		t.Fatalf("off text: %q", v.Text)
	}
	found := false
	for _, r := range v.Rows {
		if r.Label == "Can't turn on" && strings.Contains(r.Value, "Companion is on") {
			found = true
		}
	}
	if !found {
		t.Fatalf("blocked row missing: %+v", v.Rows)
	}
}

func TestPortLinkOnThisDevice(t *testing.T) {
	for host, want := range map[string]string{
		"10.0.42.145":         "http://10.0.42.145:9999/",
		"10.0.42.145:8080":    "http://10.0.42.145:9999/",
		"test-node-001.local": "http://test-node-001.local:9999/",
		"[fe80::1]:80":        "http://[fe80::1]:9999/",
		"":                    "",
		"evil.example/x@a":    "",
	} {
		v := &statusView{ActionLabel: "Open", ActionURL: ":9999/"}
		v.onThisDevice(&http.Request{Host: host})
		if v.ActionURL != want {
			t.Errorf("host %q: %q, want %q", host, v.ActionURL, want)
		}
	}
	v := &statusView{ActionURL: "https://login.tailscale.com/a/b"}
	v.onThisDevice(&http.Request{Host: "x"})
	if v.ActionURL != "https://login.tailscale.com/a/b" {
		t.Errorf("https link changed: %q", v.ActionURL)
	}
}

func TestPresentationStatusView(t *testing.T) {
	v := friendlyStatus(presentation.Status{Playing: "Lobby", Next: "Worship", NextAt: "2026-12-13T08:00:00-06:00", Slides: 4, Downloaded: 2, ToDownload: 3})
	got := fmt.Sprint(v.Rows)
	for _, want := range []string{"Next Worship, Sun 13 Dec 08:00", "Slides 4", "Downloaded 2 of 3 files"} {
		if !strings.Contains(got, want) {
			t.Errorf("rows %s lack %q", got, want)
		}
	}
	if v.Text != "Lobby" || v.Dot != "warn" {
		t.Errorf("state = %q %q", v.Dot, v.Text)
	}
}
