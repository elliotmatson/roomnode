package osupdate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCompare(t *testing.T) {
	order := []string{"0.9.0", "1.0.0-beta.1", "1.0.0-beta.2", "1.0.0-beta.10", "1.0.0-rc.1", "1.0.0", "1.0.1", "1.10.0"}
	for i := 1; i < len(order); i++ {
		if Compare(order[i-1], order[i]) >= 0 || Compare(order[i], order[i-1]) <= 0 {
			t.Errorf("%s should be older than %s", order[i-1], order[i])
		}
	}
	if Compare("c03ae38", "0.1.0") >= 0 {
		t.Error("a commit build sorts below releases")
	}
	if Compare("v1.2.3", "1.2.3") != 0 {
		t.Error("leading v")
	}
}

func ghServer(t *testing.T) *httptest.Server {
	rels := []map[string]any{
		{"tag_name": "v1.1.0-beta.1", "prerelease": true, "published_at": "2026-12-08T00:00:00Z",
			"assets": []map[string]any{{"name": "roomnode-nuc-1.1.0-beta.1.raucb", "browser_download_url": "https://x/b.raucb", "size": 10}}},
		{"tag_name": "v1.0.0", "published_at": "2026-12-01T00:00:00Z",
			"assets": []map[string]any{{"name": "roomnode-nuc-1.0.0.raucb", "browser_download_url": "https://x/a.raucb", "size": 10},
				{"name": "roomnode-pi5-1.0.0.raucb", "browser_download_url": "https://x/p.raucb"}}},
		{"tag_name": "v0.9.0", "published_at": "2026-11-01T00:00:00Z",
			"assets": []map[string]any{{"name": "roomnode-pi5-0.9.0.raucb", "browser_download_url": "https://x/p.raucb"}}},
		{"tag_name": "v2.0.0", "draft": true, "assets": []map[string]any{{"name": "roomnode-nuc-2.0.0.raucb", "browser_download_url": "https://x/d.raucb"}}},
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/releases" {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(rels)
	}))
}

func TestReleasesChannels(t *testing.T) {
	srv := ghServer(t)
	defer srv.Close()
	r := &Releases{Repo: "o/r", API: srv.URL, Target: "roomnode-nuc"}
	stable, err := r.List(context.Background(), Stable, false)
	if err != nil || len(stable) != 1 || stable[0].Version != "1.0.0" {
		t.Fatalf("stable %+v %v", stable, err)
	}
	beta, _ := r.List(context.Background(), Beta, false)
	if len(beta) != 2 || beta[0].Version != "1.1.0-beta.1" || !beta[0].Prerelease {
		t.Fatalf("beta %+v", beta)
	}
	if _, err := r.Find(context.Background(), "0.9.0"); err == nil {
		t.Fatal("0.9.0 has no NUC bundle")
	}
}

type fakeInst struct {
	mu      sync.Mutex
	req     Request
	st      Status
	reboots int
}

func (f *fakeInst) StartUpdate(_ context.Context, r Request) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.req, f.st = r, Status{State: StateInstalled, Version: r.Version}
	return nil
}
func (f *fakeInst) UpdateStatus(context.Context) (Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st, nil
}
func (f *fakeInst) Reboot(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reboots++
	return nil
}

func TestManagerInstallAndRestart(t *testing.T) {
	srv := ghServer(t)
	defer srv.Close()
	inst := &fakeInst{}
	m := &Manager{Releases: &Releases{Repo: "o/r", API: srv.URL, Target: "roomnode-nuc"}, Current: "1.0.0", Inst: inst}
	in := m.Info(context.Background(), false)
	if in.Newer || in.Latest == nil || in.Latest.Version != "1.0.0" {
		t.Fatalf("stable info %+v", in)
	}
	if err := m.Set(json.RawMessage(`{"channel":"beta"}`)); err != nil {
		t.Fatal(err)
	}
	if in = m.Info(context.Background(), false); !in.Newer || in.Latest.Version != "1.1.0-beta.1" {
		t.Fatalf("beta info %+v", in)
	}
	if err := m.Set(json.RawMessage(`{"channel":"nightly"}`)); err == nil {
		t.Fatal("unknown channel accepted")
	}
	if err := m.Install(context.Background(), "1.1.0-beta.1"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		inst.mu.Lock()
		n, u := inst.reboots, inst.req.URL
		inst.mu.Unlock()
		if n == 1 {
			if u != "https://x/b.raucb" {
				t.Fatalf("url %s", u)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no restart after install")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestJobDownloadsAndInstalls(t *testing.T) {
	bundle := strings.Repeat("x", 1<<16)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, bundle)
	}))
	defer srv.Close()
	dir := t.TempDir()
	log := filepath.Join(dir, "rauc.log")
	rauc := filepath.Join(dir, "rauc")
	os.WriteFile(rauc, []byte("#!/bin/sh\nwc -c < \"$3\" > "+log+"\n"), 0o755)
	j := &Job{WorkDir: filepath.Join(dir, "work"), Rauc: rauc, Client: srv.Client()}
	if err := j.Start(Request{URL: "http://insecure/x"}); err == nil {
		t.Fatal("http accepted")
	}
	if err := j.Start(Request{URL: srv.URL + "/b.raucb", Version: "1.1.0"}); err != nil {
		t.Fatal(err)
	}
	if err := j.Start(Request{URL: srv.URL + "/b.raucb"}); err == nil {
		t.Fatal("second update accepted while busy")
	}
	deadline := time.Now().Add(10 * time.Second)
	for j.Status().Busy() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if st := j.Status(); st.State != StateInstalled {
		t.Fatalf("status %+v", st)
	}
	got, _ := os.ReadFile(log)
	if strings.TrimSpace(string(got)) != fmt.Sprint(len(bundle)) {
		t.Fatalf("rauc saw %q bytes", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "work", "update.raucb")); !os.IsNotExist(err) {
		t.Fatal("downloaded bundle left behind")
	}
	os.WriteFile(rauc, []byte("#!/bin/sh\necho 'signature verification failed' >&2\nexit 1\n"), 0o755)
	j.Start(Request{URL: srv.URL + "/b.raucb"})
	for j.Status().Busy() {
		time.Sleep(20 * time.Millisecond)
	}
	if st := j.Status(); st.State != StateFailed || !strings.Contains(st.Error, "signature") {
		t.Fatalf("failed status %+v", st)
	}
}

func TestAutoUpdate(t *testing.T) {
	srv := ghServer(t)
	defer srv.Close()
	inst := &fakeInst{st: Status{State: StateIdle}}
	now := time.Date(2026, 12, 9, 2, 30, 0, 0, time.UTC) // 2:30
	m := &Manager{Releases: &Releases{Repo: "o/r", API: srv.URL, Target: "roomnode-nuc"}, Current: "0.9.0",
		Inst: inst, StateFile: filepath.Join(t.TempDir(), "tried.json"), Now: func() time.Time { return now }}
	ctx := context.Background()
	if v := m.autoCheck(ctx); v != "" {
		t.Fatalf("updated outside the hour: %s", v)
	}
	now = now.Add(time.Hour) // 3:30
	if v := m.autoCheck(ctx); v != "1.0.0" {
		t.Fatalf("auto update at 3 AM: %q", v)
	}
	// Suppose it rolled back: same version isn't tried again tonight.
	inst.mu.Lock()
	inst.st = Status{State: StateIdle}
	inst.mu.Unlock()
	if v := m.autoCheck(ctx); v != "" {
		t.Fatalf("retried %s", v)
	}
	// Off: nothing.
	m.Set(json.RawMessage(`{"auto":false}`))
	now = now.Add(8 * 24 * time.Hour)
	if v := m.autoCheck(ctx); v != "" {
		t.Fatalf("auto off but updated %s", v)
	}
	if err := m.Set(json.RawMessage(`{"auto_hour":24}`)); err == nil {
		t.Fatal("hour 24 accepted")
	}
}
