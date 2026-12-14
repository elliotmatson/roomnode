package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// osHeartbeat sends a heartbeat from an image install running osVersion and
// returns the update it is offered.
func (h *harness) osHeartbeat(er fleetapi.EnrollResponse, osVersion string) *fleetapi.Update {
	h.t.Helper()
	var resp fleetapi.HeartbeatResponse
	h.do("POST", "/api/v1/device/heartbeat", er.APIKey, map[string]any{"hostname": "n", "version": osVersion,
		"os_version": osVersion, "capabilities": []string{CapOSUpdate}}, 200, &resp)
	return resp.Update
}

// Two advances of the same stage move a rollout on once; a stage past the
// end (from before this was fixed) can't break heartbeats.
func TestAdvanceRace(t *testing.T) {
	h := newHarness(t)
	dev := h.enroll(h.token(false))
	var rel release
	h.do("POST", "/api/v1/releases", h.admin, release{Version: "2.0.0", BundleURL: "https://x/b"}, 201, &rel)
	var ro rollout
	h.do("POST", "/api/v1/rollouts", h.admin, map[string]any{"release_id": rel.ID, "stages": []int{1, 50, 100}}, 201, &ro)
	h.do("POST", fmt.Sprintf("/api/v1/rollouts/%d/advance", ro.ID), h.admin, nil, 200, &ro)

	// Both saw stage 1 (the next-to-last): only one moves it on.
	ctx := context.Background()
	stale := ro
	if ok, err := h.srv.advance(ctx, stale); !ok || err != nil {
		t.Fatalf("first advance: %v %v", ok, err)
	}
	if ok, err := h.srv.advance(ctx, stale); ok || err != nil {
		t.Fatalf("stale advance applied: %v %v", ok, err)
	}
	x, _ := h.srv.loadRollouts(ctx, "WHERE r.id=?", ro.ID)
	if x[0].Stage != 2 || x[0].State != "active" {
		t.Fatalf("after race: %+v", x[0])
	}
	if u := h.osHeartbeat(dev, "1.0.0"); u == nil {
		t.Fatal("last stage (100%) didn't offer the update")
	}

	// Many at once over HTTP: the stage never runs past the end.
	var ro2 rollout
	h.do("POST", "/api/v1/rollouts", h.admin, map[string]any{"release_id": rel.ID, "stages": []int{1, 50, 100}}, 201, &ro2)
	var wg sync.WaitGroup
	codes := make(chan int, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("POST", h.ts.URL+fmt.Sprintf("/api/v1/rollouts/%d/advance", ro2.ID), nil)
			req.Header.Set("Authorization", "Bearer "+h.admin)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				codes <- 0
				return
			}
			resp.Body.Close()
			codes <- resp.StatusCode
		}()
	}
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != 200 && c != 409 {
			t.Errorf("concurrent advance: %d", c)
		}
	}
	x, _ = h.srv.loadRollouts(ctx, "WHERE r.id=?", ro2.ID)
	if x[0].Stage >= len(x[0].Stages) {
		t.Fatalf("stage ran past the end: %+v", x[0])
	}

	// A stage index already past the end is read as the last stage.
	if _, err := h.srv.db.Exec(`UPDATE rollouts SET stage=9, state='active' WHERE id=?`, ro2.ID); err != nil {
		t.Fatal(err)
	}
	h.osHeartbeat(dev, "1.0.0") // panicked before
	if resp, body := h.ui("GET", "/ui/releases", nil, false); resp.StatusCode != 200 || !strings.Contains(body, "Step 3 of 3: up to 100% of the rooms") {
		t.Fatalf("releases page with a stage past the end: %d", resp.StatusCode)
	}
}

// A rollout never takes a room back to an older version, and a new rollout
// replaces older ones to the same rooms.
func TestRolloutNoDowngrade(t *testing.T) {
	h := newHarness(t)
	pilot := h.token(true, "pilot")
	a, b, c := h.enroll(pilot), h.enroll(pilot), h.enroll(pilot)
	var old, cur, next release
	h.do("POST", "/api/v1/releases", h.admin, release{Version: "0.1.0-beta.10", BundleURL: "https://x/10"}, 201, &old)
	h.do("POST", "/api/v1/releases", h.admin, release{Version: "0.1.0-beta.11", BundleURL: "https://x/11"}, 201, &cur)
	h.do("POST", "/api/v1/releases", h.admin, release{Version: "0.1.0-beta.12", BundleURL: "https://x/12"}, 201, &next)
	var roOld, roCur rollout
	h.do("POST", "/api/v1/rollouts", h.admin, map[string]any{"release_id": old.ID, "stages": []int{100}}, 201, &roOld)
	h.do("POST", "/api/v1/rollouts", h.admin, map[string]any{"release_id": cur.ID, "group": "pilot", "stages": []int{100}}, 201, &roCur)

	// A rollout to a tag leaves the one to every room running.
	x, _ := h.srv.loadRollouts(context.Background(), "WHERE r.id=?", roOld.ID)
	if x[0].State != "active" {
		t.Fatalf("tagged rollout replaced the fleet-wide one: %+v", x[0])
	}
	// a already took beta.11: the older active rollout must not offer beta.10.
	if u := h.osHeartbeat(a, "0.1.0-beta.11"); u != nil {
		t.Fatalf("downgrade offered: %+v", u)
	}
	// A test build of beta.10 is newer than beta.10, older than beta.11.
	if u := h.osHeartbeat(b, "0.1.0-beta.10.1.g19ebb46"); u == nil || u.Version != "0.1.0-beta.11" {
		t.Fatalf("test build offered %+v", u)
	}
	// A version that can't be read gets nothing rather than a guess.
	if u := h.osHeartbeat(c, "dev"); u != nil {
		t.Fatalf("unreadable version offered %+v", u)
	}

	// A new rollout to every room replaces both.
	var roNext rollout
	h.do("POST", "/api/v1/rollouts", h.admin, map[string]any{"release_id": next.ID, "stages": []int{100}}, 201, &roNext)
	var ros []rollout
	h.do("GET", "/api/v1/rollouts", h.admin, nil, 200, &ros)
	state := map[int64]string{}
	for _, r := range ros {
		state[r.ID] = r.State
	}
	if state[roOld.ID] != "superseded" || state[roCur.ID] != "superseded" || state[roNext.ID] != "active" {
		t.Fatalf("states = %v", state)
	}
	if u := h.osHeartbeat(a, "0.1.0-beta.11"); u == nil || u.Version != "0.1.0-beta.12" {
		t.Fatalf("newest not offered: %+v", u)
	}
	_, body := h.ui("GET", "/ui/releases", nil, false)
	if !strings.Contains(body, "Replaced") {
		t.Fatal("releases page doesn't show the replaced rollout")
	}
	resp, _ := h.ui("POST", fmt.Sprintf("/ui/rollouts/%d/advance", roOld.ID), url.Values{}, true)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("advance replaced: %d", resp.StatusCode)
	}
}

func TestUpgrade(t *testing.T) {
	for _, tc := range []struct {
		running, target string
		want            bool
	}{
		{"0.1.0-beta.10", "0.1.0-beta.11", true},
		{"0.1.0-beta.11", "0.1.0-beta.10", false},
		{"0.1.0-beta.10.1.g19ebb46", "0.1.0-beta.11", true},
		{"0.1.0-beta.10.1.g19ebb46", "0.1.0-beta.10", false},
		{"0.1.0-beta.11", "0.1.0", true},
		{"0.1.0", "0.1.0-beta.12", false},
		{"1.0", "2.0", true},
		{"2", "1.1.0", false},
		{"v1.0.0", "1.0.1", true},
		{"1.0.0", "1.0.0", false},
		{"", "1.0.0", false},
		{"dev", "1.0.0", false},
		{"1.0.0", "latest", false},
		{"1.0.0.0", "2.0.0", false},
		{"1.0.0-", "2.0.0", false},
	} {
		if got := upgrade(tc.running, tc.target); got != tc.want {
			t.Errorf("upgrade(%q, %q) = %v", tc.running, tc.target, got)
		}
	}
}
