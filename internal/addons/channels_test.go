package addons

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// bitfocusFake serves a Bitfocus release list and the archives it names.
type bitfocusFake struct {
	mu       sync.Mutex
	builds   map[string][]string // channel -> versions, newest first
	data     []byte
	fetched  []string
	badHosts bool
}

func (f *bitfocusFake) fetch(_ context.Context, u string, w io.Writer) error {
	f.mu.Lock()
	f.fetched = append(f.fetched, u)
	f.mu.Unlock()
	if strings.HasPrefix(u, "https://api.bitfocus.io/v1/product/companion/packages?branch=") {
		ch := strings.TrimSuffix(strings.TrimPrefix(u, "https://api.bitfocus.io/v1/product/companion/packages?branch="), "&limit=200")
		host := "cf-pub.bitfocus.io"
		if f.badHosts {
			host = "evil.example"
		}
		var ps []string
		for _, v := range f.builds[ch] {
			ps = append(ps,
				fmt.Sprintf(`{"version":"v%s","target":"linux-img","uri":"https://%s/c-%s.img.xz"}`, v, host, v),
				fmt.Sprintf(`{"version":"v%s","target":"linux-arm64-tgz","uri":"https://%s/c-arm-%s.tar.gz"}`, v, host, v),
				fmt.Sprintf(`{"version":"v%s","target":"linux-tgz","uri":"https://%s/c-%s.tar.gz"}`, v, host, v))
		}
		_, err := io.WriteString(w, `{"packages":[`+strings.Join(ps, ",")+`]}`)
		return err
	}
	if strings.HasPrefix(u, "https://cf-pub.bitfocus.io/c-") || strings.HasPrefix(u, "https://example.invalid/") {
		_, err := w.Write(f.data)
		return err
	}
	return fmt.Errorf("unexpected fetch %s", u)
}

func channelInstaller(t *testing.T) (*LocalInstaller, *bitfocusFake) {
	t.Helper()
	f := &bitfocusFake{builds: map[string][]string{"stable": {"5.1.4", "5.1.3"}, "beta": {"5.2.0+10353-main-6f404e25a4"}},
		data: tarGz(t, companionTree())}
	r, _ := testRelease(t, "5.1.4", f.data)
	r.Product = "companion"
	l, _ := newTestInstaller(t, r, f.fetch)
	return l, f
}

func installWant(t *testing.T, l *LocalInstaller, w Want) InstallStatus {
	t.Helper()
	if err := l.Install(context.Background(), "companion", w); err != nil {
		t.Fatal(err)
	}
	l.Wait()
	st, _ := l.InstallStatus(context.Background(), "companion")
	return st
}

func TestInstallFromChannels(t *testing.T) {
	l, f := channelInstaller(t)

	// A particular stable build, then the newest beta.
	st := installWant(t, l, Want{Channel: ChannelStable, Version: "5.1.3"})
	if st.State != InstallDone || st.Installed != "5.1.3" || st.Channel != ChannelStable {
		t.Fatalf("stable 5.1.3: %+v", st)
	}
	st = installWant(t, l, Want{Channel: ChannelBeta})
	beta := "5.2.0+10353-main-6f404e25a4"
	if st.State != InstallDone || st.Installed != beta {
		t.Fatalf("beta: %+v", st)
	}
	if target, _ := os.Readlink(filepath.Join(l.BaseDir, "companion", "current")); target != beta {
		t.Errorf("current -> %q", target)
	}
	if _, err := os.Stat(filepath.Join(l.BaseDir, "companion", "5.1.3")); !os.IsNotExist(err) {
		t.Errorf("old build kept: %v", err)
	}

	// Newest without Upgrade keeps what's in, without asking Bitfocus.
	f.builds["beta"] = append([]string{"5.2.0+10400-main-aaaaaaaaaa"}, f.builds["beta"]...)
	n := len(f.fetched)
	if st = installWant(t, l, Want{Channel: ChannelBeta}); st.Installed != beta || len(f.fetched) != n {
		t.Fatalf("newest without upgrade: %+v, fetched %v", st, f.fetched[n:])
	}
	// The nightly update moves to the newer build.
	if st = installWant(t, l, Want{Channel: ChannelBeta, Upgrade: true}); st.Installed != "5.2.0+10400-main-aaaaaaaaaa" {
		t.Fatalf("upgrade: %+v", st)
	}
	// Back to the recommended, checksummed release.
	if st = installWant(t, l, Want{}); st.Installed != "5.1.4" || st.Channel != "" {
		t.Fatalf("recommended: %+v", st)
	}
	for _, u := range f.fetched {
		if strings.Contains(u, "img.xz") || strings.Contains(u, "-arm-") {
			t.Errorf("fetched another target: %s", u)
		}
	}
}

func TestInstallFromChannelRefusesOtherHostsAndUnknownVersions(t *testing.T) {
	l, f := channelInstaller(t)
	if st := installWant(t, l, Want{Channel: ChannelStable, Version: "9.9.9"}); st.State != InstallFailed || !strings.Contains(st.Error, "no longer lists") {
		t.Fatalf("unknown version: %+v", st)
	}
	f.badHosts = true
	if st := installWant(t, l, Want{Channel: ChannelStable}); st.State != InstallFailed {
		t.Fatalf("other host: %+v", st)
	}
	for _, u := range f.fetched {
		if strings.Contains(u, "evil.example") {
			t.Fatalf("downloaded from %s", u)
		}
	}
}

func TestWantCheck(t *testing.T) {
	for _, w := range []Want{{}, {Channel: "stable"}, {Channel: "beta", Version: "5.2.0+10353-main-6f404e25a4"}, {Channel: "stable", Version: "3.9.0"}} {
		if err := w.Check(); err != nil {
			t.Errorf("%+v: %v", w, err)
		}
	}
	for _, w := range []Want{{Channel: "nightly"}, {Version: "5.1.3"}, {Channel: "stable", Version: "../x"}, {Channel: "beta", Version: "5 1"}, {Channel: "stable", Version: "v5"}} {
		if err := w.Check(); err == nil {
			t.Errorf("%+v accepted", w)
		}
	}
}

func TestCheckBuildURL(t *testing.T) {
	for _, u := range []string{"https://cf-pub.bitfocus.io/companion/x.tar.gz", "https://s4.bitfocus.io/builds/y.tar.gz"} {
		if err := checkBuildURL(u); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{"http://cf-pub.bitfocus.io/x.tar.gz", "https://bitfocus.io.evil/x.tar.gz", "https://cf-pub.bitfocus.io:8443/x.tar.gz",
		"https://u@s4.bitfocus.io/x.tar.gz", "https://s4.bitfocus.io/x.img.xz", "file:///x.tar.gz"} {
		if err := checkBuildURL(u); err == nil {
			t.Errorf("%s accepted", u)
		}
	}
}

// Automatic updates go only to an enabled add-on following a channel's newest build.
func TestAutoUpdate(t *testing.T) {
	r := newRig()
	a, inst := NewCompanion(r.env), r.inst
	set := func(s string) {
		t.Helper()
		if err := a.Set(json.RawMessage(s)); err != nil {
			t.Fatal(err)
		}
	}
	calls := func() int { inst.mu.Lock(); defer inst.mu.Unlock(); return len(inst.Wants) }

	set(`{"enabled":true,"channel":"beta","auto_update":true,"admin_port":8000,"admin_address":"0.0.0.0"}`)
	n := calls()
	if err := a.AutoUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls() != n+1 || inst.Wants[n] != (Want{Channel: ChannelBeta, Upgrade: true}) {
		t.Fatalf("wants %+v", inst.Wants)
	}
	for _, s := range []string{
		`{"enabled":true,"channel":"beta","version":"5.2.0+1","auto_update":true,"admin_port":8000,"admin_address":"0.0.0.0"}`,
		`{"enabled":true,"channel":"stable","auto_update":false,"admin_port":8000,"admin_address":"0.0.0.0"}`,
		`{"enabled":false,"channel":"beta","auto_update":true,"admin_port":8000,"admin_address":"0.0.0.0"}`,
	} {
		set(s)
		n := calls()
		if err := a.AutoUpdate(context.Background()); err != nil || calls() != n {
			t.Errorf("%s: updated (%v)", s, err)
		}
	}
	if err := a.Set(json.RawMessage(`{"enabled":true,"channel":"nightly","admin_port":8000,"admin_address":"0.0.0.0"}`)); err == nil {
		t.Error("unknown channel accepted")
	}
}

func TestAutoUpdateWindow(t *testing.T) {
	zone := func() string { return "America/Chicago" }
	loc, _ := time.LoadLocation("America/Chicago")
	for h, want := range map[int]bool{1: false, 2: true, 4: true, 5: false, 14: false} {
		if got := inAutoUpdateWindow(time.Date(2026, 12, 9, h, 30, 0, 0, loc).UTC(), zone); got != want {
			t.Errorf("%d:30 Chicago: %v", h, got)
		}
	}
}

func TestChannelChangeResetsBuild(t *testing.T) {
	cases := []struct {
		prev, next, want ReleaseChoice
	}{
		// The form sends the old channel's build back with the new channel.
		{ReleaseChoice{Channel: ChannelBeta, Version: "3.8.0-816+1d969ca"}, ReleaseChoice{Channel: ChannelStable, Version: "3.8.0-816+1d969ca"}, ReleaseChoice{Channel: ChannelStable}},
		{ReleaseChoice{Channel: ChannelBeta, Version: "3.8.0-816+1d969ca"}, ReleaseChoice{Version: "3.8.0-816+1d969ca"}, ReleaseChoice{}},
		// A build picked in the same save, or with the channel unchanged, stays.
		{ReleaseChoice{Channel: ChannelBeta}, ReleaseChoice{Channel: ChannelStable, Version: "3.9.0"}, ReleaseChoice{Channel: ChannelStable, Version: "3.9.0"}},
		{ReleaseChoice{Channel: ChannelBeta, Version: "a"}, ReleaseChoice{Channel: ChannelBeta, Version: "3.8.0"}, ReleaseChoice{Channel: ChannelBeta, Version: "3.8.0"}},
	}
	for _, c := range cases {
		got := c.next
		got.carry(c.prev)
		if got != c.want {
			t.Errorf("carry(%+v) onto %+v = %+v, want %+v", c.prev, c.next, got, c.want)
		}
	}
}

func TestEmptyChannelIsStable(t *testing.T) {
	r := newRig()
	a := NewSatellite(r.env)
	if got := a.Settings().Channel; got != ChannelStable {
		t.Errorf("default channel %q", got)
	}
	// Saved before only Bitfocus's channels were offered.
	if err := a.Set(json.RawMessage(`{"enabled":false,"channel":"","version":""}`)); err != nil {
		t.Fatal(err)
	}
	if got := a.Settings().Channel; got != ChannelStable {
		t.Errorf("saved empty channel read as %q", got)
	}
	for _, f := range a.Fields() {
		if f.Key == "channel" {
			for _, c := range f.Choices {
				if c.Value != ChannelStable && c.Value != ChannelBeta {
					t.Errorf("channel menu offers %+v", c)
				}
			}
		}
	}
}

func TestWebPageLinks(t *testing.T) {
	if got := (webPage{Label: "x", Port: 9999}).action().URL; got != ":9999/" {
		t.Errorf("satellite link %q", got)
	}
	r := newRig()
	c := NewCompanion(r.env)
	if err := c.Set(json.RawMessage(`{"enabled":false,"admin_address":"127.0.0.1"}`)); err != nil {
		t.Fatal(err)
	}
	if x := c.spec.Extra(context.Background(), r.env, c.Settings()); x != nil {
		t.Errorf("loopback Companion still linked: %+v", x)
	}
}
