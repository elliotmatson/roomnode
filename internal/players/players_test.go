package players

import (
	"context"
	"errors"
	"github.com/elliotmatson/roomnode/internal/sources"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProc is a process controlled by the test.
type fakeProc struct {
	pid  int
	out  io.Writer
	exit chan error
	once sync.Once
}

func (p *fakeProc) PID() int    { return p.pid }
func (p *fakeProc) Wait() error { return <-p.exit }
func (p *fakeProc) Stop() error {
	p.once.Do(func() { p.exit <- errors.New("signal: terminated") })
	return nil
}
func (p *fakeProc) crash() { p.once.Do(func() { p.exit <- errors.New("exit status 1") }) }

// fakeLauncher records launches and hands out fakeProcs.
type fakeLauncher struct {
	mu    sync.Mutex
	cmds  []Cmd
	procs chan *fakeProc
	fail  bool
}

func newLauncher() *fakeLauncher { return &fakeLauncher{procs: make(chan *fakeProc, 16)} }

func (l *fakeLauncher) start(cmd Cmd, out io.Writer) (Proc, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cmds = append(l.cmds, cmd)
	if l.fail {
		return nil, errors.New("no such file")
	}
	p := &fakeProc{pid: 100 + len(l.cmds), out: out, exit: make(chan error, 1)}
	l.procs <- p
	return p, nil
}

func (l *fakeLauncher) next(t *testing.T) *fakeProc {
	t.Helper()
	select {
	case p := <-l.procs:
		return p
	case <-time.After(2 * time.Second):
		t.Fatal("process not started")
		return nil
	}
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestSupervisorRestartsWithBackoff(t *testing.T) {
	l := newLauncher()
	s := &Supervisor{Name: "t", Start: l.start, MinBackoff: 10 * time.Millisecond, MaxBackoff: 40 * time.Millisecond, StableAfter: time.Hour}
	s.Run(context.Background(), Cmd{Path: "x"})
	p1 := l.next(t)
	eventually(t, func() bool { return s.State().Running && s.State().PID == p1.pid })

	t0 := time.Now()
	p1.crash()
	p2 := l.next(t)
	if d := time.Since(t0); d < 10*time.Millisecond {
		t.Fatalf("restarted too fast: %v", d)
	}
	eventually(t, func() bool { return s.State().Restarts == 1 && s.State().Running })
	if !strings.Contains(s.State().Err.Error(), "exit status 1") {
		t.Fatalf("err = %v", s.State().Err)
	}
	p2.crash()
	l.next(t).crash()
	l.next(t)
	eventually(t, func() bool { return s.State().Restarts == 3 })

	s.Stop()
	if s.State().Running || s.Active() {
		t.Fatal("still running after Stop")
	}
}

func TestSupervisorStartFailureRetries(t *testing.T) {
	l := newLauncher()
	l.fail = true
	s := &Supervisor{Start: l.start, MinBackoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond}
	s.Run(context.Background(), Cmd{Path: "missing"})
	eventually(t, func() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.cmds) >= 3 })
	if s.State().Running || s.State().Err == nil {
		t.Fatalf("state %+v", s.State())
	}
	s.Stop()
}

func TestUxPlayArgsAndLogParsing(t *testing.T) {
	l := newLauncher()
	u := NewUxPlay(UxPlayConfig{Name: "Room 101", Resolution: "1920x1080", FPS: 30, Access: "first"}, Common{Start: l.start})
	want := []string{"-n", "Room 101", "-nh", "-vs", "waylandsink", "-nohold", "-s", "1920x1080", "-fps", "30", "-pin"}
	if !reflect.DeepEqual(u.Args(), want) {
		t.Fatalf("args %q", u.Args())
	}
	changes := make(chan struct{}, 32)
	u.SetOnChange(func() { changes <- struct{}{} })
	if err := u.Start(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	p := l.next(t)
	eventually(t, func() bool { return u.Status().Running })
	if u.Status().Connected {
		t.Fatal("connected before any client")
	}

	io.WriteString(p.out, "Initialized server socket(s)\nconnection request from Elliot's iPhone (iPhone14,2) with deviceID = 1A:2B\n")
	eventually(t, func() bool { return u.Status().Connected })
	io.WriteString(p.out, "raop_rtp_mirror width_source = 1170.000000 height_source = 2532.000000 width = 1080.000000 height = 2338.000000\n")
	eventually(t, func() bool { return u.Status().Resolution == "1080x2338" })
	if u.Status().FrameRate != "30" {
		t.Fatal(u.Status().FrameRate)
	}
	io.WriteString(p.out, "Connection closed for socket 5\n")
	eventually(t, func() bool { return !u.Status().Connected && u.Status().Resolution == "" })

	// The window alone also counts as connected; closing it disconnects.
	u.WindowChanged(true)
	if !u.Status().Connected {
		t.Fatal("window present should mean connected")
	}
	u.WindowChanged(false)
	if u.Status().Connected {
		t.Fatal("window gone should mean disconnected")
	}

	// Starting again with the same target is a no-op.
	u.Start(context.Background(), "")
	select {
	case <-l.procs:
		t.Fatal("restarted on duplicate Start")
	case <-time.After(20 * time.Millisecond):
	}
	u.Stop()
	if u.Status().Running {
		t.Fatal("running after stop")
	}
}

func TestUxPlayPIN(t *testing.T) {
	if got := ParsePIN(`*** CLIENT MUST NOW ENTER PIN = "0427" AS AIRPLAY PASSWORD`); got != "0427" {
		t.Fatalf("ParsePIN = %q", got)
	}
	if got := ParsePIN("client sent PAIR-PIN-START request"); got != "" {
		t.Fatalf("ParsePIN = %q", got)
	}
	old := PINTimeout
	PINTimeout = 50 * time.Millisecond
	defer func() { PINTimeout = old }()

	l := newLauncher()
	u := NewUxPlay(UxPlayConfig{Access: "first"}, Common{Start: l.start})
	u.Start(context.Background(), "")
	p := l.next(t)
	eventually(t, func() bool { return u.Status().Running })
	io.WriteString(p.out, "connection request from Anna's iPhone (iPhone15,2) with deviceID = 1A:2B\nclient sent PAIR-PIN-START request\n*** CLIENT MUST NOW ENTER PIN = \"5309\" AS AIRPLAY PASSWORD\n")
	eventually(t, func() bool { st := u.Status(); return st.PIN == "5309" && st.Client == "Anna's iPhone" })
	if u.Status().Connected {
		t.Fatal("connected while the code is still being typed")
	}
	io.WriteString(p.out, "pair-pin-setup success\n")
	eventually(t, func() bool { st := u.Status(); return st.PIN == "" && st.Connected })

	// A code nobody types disappears after PINTimeout.
	io.WriteString(p.out, "*** CLIENT MUST NOW ENTER PIN = \"1111\" AS AIRPLAY PASSWORD\n")
	eventually(t, func() bool { return u.Status().PIN == "1111" })
	eventually(t, func() bool { return u.Status().PIN == "" })
	u.Stop()
}

func TestUxPlayParseTable(t *testing.T) {
	for _, tc := range []struct {
		lines []string
		want  bool
	}{
		{[]string{"Accepted IPv4 client on socket 33"}, true},
		{[]string{"Begin streaming to GStreamer video pipeline"}, true},
		{[]string{"Open connections: 1"}, true},
		{[]string{"Open connections: 1", "Open connections: 0"}, false},
		{[]string{"Accepted IPv6 client on socket 33", "***ERROR lost connection with client (network problem?)"}, false},
		{[]string{"Using GStreamer video sink waylandsink"}, false},
	} {
		u := NewUxPlay(UxPlayConfig{}, Common{})
		for _, l := range tc.lines {
			u.parseLine(l)
		}
		u.smu.Lock()
		got := u.logConn
		u.smu.Unlock()
		if got != tc.want {
			t.Errorf("%q: connected=%v want %v", tc.lines, got, tc.want)
		}
	}
}

func TestChromiumArgsAndRestartOnNewURL(t *testing.T) {
	l := newLauncher()
	c := NewChromium("web", ChromiumConfig{ProfileDir: "/var/lib/roomnode/chromium-web", AppID: "roomnode-web"}, Common{Start: l.start, Env: []string{"WAYLAND_DISPLAY=wayland-1"}})
	if err := c.Start(context.Background(), ""); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("empty URL: %v", err)
	}
	c.Start(context.Background(), "https://example.com")
	l.next(t)
	args := l.cmds[0].Args
	for _, f := range []string{"--kiosk", "--ozone-platform=wayland", "--user-data-dir=/var/lib/roomnode/chromium-web", "--class=roomnode-web"} {
		if !contains(args, f) {
			t.Errorf("missing %s in %q", f, args)
		}
	}
	if args[len(args)-1] != "https://example.com" || l.cmds[0].Path != "chromium" || l.cmds[0].Env[0] != "WAYLAND_DISPLAY=wayland-1" {
		t.Fatalf("cmd %+v", l.cmds[0])
	}
	eventually(t, func() bool { return c.Status().Connected })
	c.Start(context.Background(), "https://other.example")
	l.next(t)
	eventually(t, func() bool { return c.Status().Target == "https://other.example" && c.Status().Running })
	c.Stop()
}

func TestNDI(t *testing.T) {
	l := newLauncher()
	n := NewNDI(NDIConfig{}, Common{Start: l.start})
	if err := n.Start(context.Background(), "CAM1"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("want ErrNotConfigured, got %v", err)
	}
	n = NewNDI(NDIConfig{Command: `/usr/bin/ndi-view --source "{source}" --fullscreen`}, Common{Start: l.start})
	n.Start(context.Background(), "STUDIO (Cam 1)")
	l.next(t)
	got := l.cmds[0]
	if got.Path != "/usr/bin/ndi-view" || !reflect.DeepEqual(got.Args, []string{"--source", "STUDIO (Cam 1)", "--fullscreen"}) {
		t.Fatalf("cmd %+v", got)
	}
	n.Stop()
}

func TestSplitCommand(t *testing.T) {
	for in, want := range map[string][]string{
		`a b  c`:           {"a", "b", "c"},
		`a "b c" 'd e'`:    {"a", "b c", "d e"},
		`a\ b ""`:          {"a b", ""},
		`x --name='it''s'`: {"x", "--name=its"},
	} {
		got, err := SplitCommand(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "  ", `a "b`} {
		if _, err := SplitCommand(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// uxplay runs under stdbuf so its printf output reaches us line by line
// (the PIN prompt above all).
func TestUxPlayStdbuf(t *testing.T) {
	l := newLauncher()
	u := NewUxPlay(UxPlayConfig{Name: "R", Stdbuf: "/usr/bin/stdbuf"}, Common{Start: l.start})
	if err := u.Start(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	l.next(t)
	l.mu.Lock()
	cmd := l.cmds[0]
	l.mu.Unlock()
	if cmd.Path != "/usr/bin/stdbuf" || len(cmd.Args) < 4 || cmd.Args[0] != "-oL" || cmd.Args[1] != "-eL" || cmd.Args[2] != "uxplay" || cmd.Args[3] != "-n" {
		t.Fatalf("%s %q", cmd.Path, cmd.Args)
	}
	u.Stop()
}

func TestNDIViewerStatusLines(t *testing.T) {
	l := newLauncher()
	n := NewNDI(NDIConfig{Command: `/usr/bin/roomnode-ndi-view --source {source}`}, Common{Start: l.start})
	if err := n.Start(context.Background(), "CAM 1"); err != nil {
		t.Fatal(err)
	}
	p := l.next(t)
	eventually(t, func() bool { return n.Status().Running })
	if !n.Status().Connected {
		t.Fatal("a running viewer that has said nothing yet counts as connected")
	}
	io.WriteString(p.out, "roomnode-ndi: connecting to CAM 1\nroomnode-ndi: no video\n")
	eventually(t, func() bool { return !n.Status().Connected })
	io.WriteString(p.out, "roomnode-ndi: video 1920x1080 30000/1001\n")
	eventually(t, func() bool { return n.Status().Connected })
	if st := n.Status(); st.Resolution != "1920x1080" || st.FrameRate != "29.97" {
		t.Fatalf("%+v", st)
	}
	io.WriteString(p.out, "roomnode-ndi: video 1280x720 50/1\n")
	eventually(t, func() bool { return n.Status().Resolution == "1280x720" && n.Status().FrameRate == "50" })
	n.Stop()
}

func TestChromiumClearsStaleProfileLock(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "SingletonLock")
	if err := os.Symlink("roomnode-6b06d8-838", lock); err != nil {
		t.Fatal(err)
	}
	ch := NewChromium(sources.KindIdle, ChromiumConfig{ProfileDir: dir}, Common{})
	cmd, err := ch.build("http://127.0.0.1/idle/")
	if err != nil || cmd.Before == nil {
		t.Fatalf("cmd %+v err %v", cmd, err)
	}
	cmd.Before()
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatal("stale SingletonLock left behind")
	}
}

func TestUxPlayAccessArgs(t *testing.T) {
	for access, want := range map[string][]string{
		"":         nil,
		"first":    {"-pin"},
		"every":    {"-pw"},
		"fixed":    {"-pin", "4321"},
		"password": {"-pw", "secret99"},
	} {
		a := NewUxPlay(UxPlayConfig{Access: access, PIN: "4321", Password: "secret99"}, Common{}).Args()
		tail := a[6:]
		if len(want) == 0 && len(tail) != 0 || len(want) > 0 && !slices.Equal(tail, want) {
			t.Errorf("%q: %v", access, a)
		}
	}
	// A fixed code is in uxplay's log but must not go on screen.
	u := NewUxPlay(UxPlayConfig{Access: "fixed", PIN: "4321"}, Common{})
	u.parseLine(`*** CLIENT MUST NOW ENTER PIN = "4321" AS AIRPLAY PASSWORD`)
	if u.pin != "" {
		t.Error("fixed code shown")
	}
	u = NewUxPlay(UxPlayConfig{Access: "every"}, Common{})
	u.parseLine(`*** CLIENT MUST NOW ENTER PIN = "0815" AS AIRPLAY PASSWORD`)
	if u.pin != "0815" {
		t.Errorf("random code not shown: %q", u.pin)
	}
}
