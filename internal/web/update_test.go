package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/elliotmatson/roomnode/internal/osupdate"
)

type fakeUpdater struct {
	mu  sync.Mutex
	req *osupdate.Request
}

func (f *fakeUpdater) StartUpdate(_ context.Context, r osupdate.Request) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.req = &r
	return nil
}
func (f *fakeUpdater) UpdateStatus(context.Context) (osupdate.Status, error) {
	return osupdate.Status{State: osupdate.StateIdle}, nil
}
func (f *fakeUpdater) Reboot(context.Context) error { return nil }

func TestDevicePageSoftwareUpdate(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{
			{"tag_name": "v1.1.0", "published_at": "2026-12-08T00:00:00Z",
				"assets": []map[string]any{{"name": "roomnode-nuc-1.1.0.raucb", "browser_download_url": "https://x/1.1.0.raucb"}}},
			{"tag_name": "v1.0.0", "published_at": "2026-12-01T00:00:00Z",
				"assets": []map[string]any{{"name": "roomnode-nuc-1.0.0.raucb", "browser_download_url": "https://x/1.0.0.raucb"}}},
		})
	}))
	defer gh.Close()
	inst := &fakeUpdater{}
	mgr := &osupdate.Manager{Releases: &osupdate.Releases{API: gh.URL, Repo: "o/r", Target: "roomnode-nuc"}, Current: "1.0.0", Inst: inst}
	e := newEnv(t, func(e *env, o *Options) {
		if err := e.store.Register(mgr); err != nil {
			t.Fatal(err)
		}
		o.Updates = mgr
	})
	csrf := e.setupAndLogin()
	_, body := e.do("GET", "/system/updates", nil, nil)
	for _, want := range []string{"Software", "Update to 1.1.0", "All versions", "Install from a file"} {
		if !strings.Contains(body, want) {
			t.Errorf("updates page lacks %q", want)
		}
	}
	resp, _ := e.postForm("/system/update", map[string][]string{"csrf_token": {csrf}, "version": {"1.1.0"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("update: %d", resp.StatusCode)
	}
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.req == nil || inst.req.URL != "https://x/1.1.0.raucb" {
		t.Fatalf("request %+v", inst.req)
	}
}

func TestBootLog(t *testing.T) {
	var gotPrev bool
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("[]")) }))
	defer gh.Close()
	mgr := &osupdate.Manager{Releases: &osupdate.Releases{API: gh.URL, Repo: "o/r", Target: "roomnode-nuc"}, Current: "1.0.0", Inst: &fakeUpdater{}}
	e := newEnv(t, func(e *env, o *Options) {
		if err := e.store.Register(mgr); err != nil {
			t.Fatal(err)
		}
		o.Updates = mgr
		o.BootLog = func(_ context.Context, previous bool) ([]byte, error) {
			gotPrev = previous
			return []byte("kernel: hello\n"), nil
		}
	})
	e.setupAndLogin()
	resp, body := e.do("GET", "/system/log?boot=previous", nil, nil)
	if resp.StatusCode != 200 || body != "kernel: hello\n" || !gotPrev {
		t.Fatalf("got %d %q prev=%v", resp.StatusCode, body, gotPrev)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content type %q", ct)
	}
	if _, page := e.do("GET", "/diagnostics", nil, nil); !strings.Contains(page, "/system/log?boot=previous") {
		t.Error("diagnostics lacks the log link")
	}
}
