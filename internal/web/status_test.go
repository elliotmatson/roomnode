package web

import (
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/addons"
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
