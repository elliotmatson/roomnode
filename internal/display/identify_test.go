package display

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestIdentifyShowsNameThenReturns(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com"}`)
	r.src.Select("Web")
	eventually(t, func() bool { return r.showing() == "Web" })

	// The idle page picks it up: Identify returns as soon as it does.
	srv := httptest.NewServer(r.m.Handler())
	defer srv.Close()
	go func() {
		for i := 0; i < 200; i++ {
			res, err := http.Get(srv.URL + "/idle/info")
			if err == nil {
				var in IdleInfo
				err = json.NewDecoder(res.Body).Decode(&in)
				res.Body.Close()
				if err == nil && in.Identify {
					return
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	start := time.Now()
	if err := r.m.Identify(context.Background(), 400*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 300*time.Millisecond {
		t.Fatalf("Identify blocked for %v", took)
	}
	if r.showing() != "Idle" || !r.m.IdleInfo().Identify {
		t.Fatalf("showing %s during identify", r.showing())
	}
	eventually(t, func() bool { return r.showing() == "Web" && !r.m.IdleInfo().Identify })
}

func TestIdentifyReturnsWithoutPage(t *testing.T) {
	r := newRig(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := r.m.Identify(ctx, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("Identify waited past its context")
	}
}

func TestIdentifyNotStarted(t *testing.T) {
	m := New(Options{Compositor: &fakeComp{}})
	if err := m.Identify(context.Background(), time.Second); err == nil {
		t.Fatal("identify before start")
	}
}

func TestSetupCodeAndAddresses(t *testing.T) {
	m := New(Options{Compositor: &fakeComp{}})
	needs := true
	m.SetSetup(func() bool { return needs }, 80)
	if in := m.IdleInfo(); in.SetupCode != "" {
		t.Fatal("code without a provider")
	}
	m.SetSetupCode(func() string { return "482913" })
	if in := m.IdleInfo(); in.SetupCode != "482913" {
		t.Fatalf("code %q", in.SetupCode)
	}
	needs = false
	if in := m.IdleInfo(); in.SetupCode != "" {
		t.Fatal("code shown after setup")
	}
	got := setupIPs([]string{"10.0.0.5", "100.101.102.103", "fd7a:115c:a1e0::1", "fd00::5"})
	if strings.Join(got, " ") != "10.0.0.5 fd00::5" {
		t.Fatal(got)
	}
}

func TestPagesRefuseOtherHosts(t *testing.T) {
	m := New(Options{Compositor: &fakeComp{}})
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()
	for host, want := range map[string]int{"evil.example": 403, "evil.example:6791": 403, "localhost:6791": 200, "127.0.0.1": 200, "[::1]:6791": 200} {
		req, _ := http.NewRequest("GET", srv.URL+"/idle/info", nil)
		req.Host = host
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%s: %d, want %d", host, res.StatusCode, want)
		}
	}
}

func TestNoticeShowsIdleThenReturns(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com"}`)
	r.src.Select("Web")
	eventually(t, func() bool { return r.showing() == "Web" })

	r.m.SetNotice(&Notice{Title: "Updating", Detail: "Downloading", Percent: 10})
	eventually(t, func() bool { return r.showing() == "Idle" })
	if n := r.m.IdleInfo().Notice; n == nil || n.Title != "Updating" || n.Percent != 10 {
		t.Fatalf("idle info notice %+v", n)
	}
	// Progress updates the notice without changing what's shown.
	r.m.SetNotice(&Notice{Title: "Updating", Detail: "Downloading", Percent: 60})
	if n := r.m.IdleInfo().Notice; n == nil || n.Percent != 60 || r.showing() != "Idle" {
		t.Fatalf("notice %+v showing %s", n, r.showing())
	}
	r.m.SetNotice(nil)
	eventually(t, func() bool { return r.showing() == "Web" && r.m.IdleInfo().Notice == nil })
}
