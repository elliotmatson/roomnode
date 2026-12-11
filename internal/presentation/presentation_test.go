package presentation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func sum(b string) string {
	h := sha256.Sum256([]byte(b))
	return hex.EncodeToString(h[:])
}

type fakeFetch struct {
	mu    sync.Mutex
	files map[string]string
	calls int
}

func (f *fakeFetch) Download(_ context.Context, name string, w io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	b, ok := f.files[name]
	if !ok {
		return errors.New("404")
	}
	_, err := io.WriteString(w, b)
	return err
}

func settings(t *testing.T, s Settings) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParse(t *testing.T) {
	good := Settings{Playing: "p1", Presentations: []Presentation{{ID: "p1", Name: "Lobby", Slides: []Slide{
		{Type: TypeImage, Content: "a.jpg", SHA256: sum("a")},
		{Type: TypeWeb, URL: "https://example.org", Seconds: 30},
		{Type: TypeNDI, Source: "PC (Output 1)"},
		{Type: TypeImage, Content: "Easter 2026 (wide).PNG", SHA256: sum("e")},
		{Type: "hologram"}, // newer type: dropped
	}}}}
	s, err := Parse(settings(t, good))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(s.Presentations[0].Slides); n != 4 {
		t.Fatalf("slides = %d, want 4 (unknown type dropped)", n)
	}
	for _, bad := range []Settings{
		{Playing: "nope", Presentations: good.Presentations},
		{Presentations: []Presentation{{ID: "p", Slides: []Slide{{Type: TypeImage, Content: "../x.jpg", SHA256: sum("x")}}}}},
		{Presentations: []Presentation{{ID: "p", Slides: []Slide{{Type: TypeImage, Content: "x.jpg", SHA256: "abc"}}}}},
		{Presentations: []Presentation{{ID: "p", Slides: []Slide{{Type: TypeImage, Content: "a/x.jpg", SHA256: sum("x")}}}}},
		{Presentations: []Presentation{{ID: "p", Slides: []Slide{{Type: TypeImage, Content: ".hidden", SHA256: sum("x")}}}}},
		{Presentations: []Presentation{{ID: "p", Slides: []Slide{{Type: TypeWeb, URL: "file:///etc/passwd"}}}}},
		{Presentations: []Presentation{{ID: "p", Slides: []Slide{{Type: TypeNDI}}}}},
		{Presentations: []Presentation{{ID: "p", Slides: []Slide{{Type: TypeWeb, URL: "https://a.b", Seconds: -1}}}}},
		{Presentations: []Presentation{{ID: "p"}, {ID: "p"}}},
	} {
		if _, err := Parse(settings(t, bad)); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestDownloadPruneAndPlay(t *testing.T) {
	dir := t.TempDir()
	f := &fakeFetch{files: map[string]string{"a.jpg": "a", "v.mp4": "v", "bad.jpg": "not what the checksum says"}}
	changes := 0
	p := New(Options{Dir: dir, Fetch: f, OnChange: func() { changes++ },
		Probe: func(context.Context, string) (time.Duration, error) { return 20 * time.Second, nil }})
	s := Settings{Playing: "p1", Presentations: []Presentation{{ID: "p1", Name: "Lobby", Slides: []Slide{
		{Type: TypeImage, Content: "a.jpg", SHA256: sum("a")},
		{Type: TypeVideo, Content: "v.mp4", SHA256: sum("v")},
		{Type: TypeImage, Content: "bad.jpg", SHA256: sum("bad")},
		{Type: TypeWeb, URL: "https://example.org", Seconds: 30},
	}}}}
	if err := p.Set(settings(t, s)); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, sum("old")+".jpg")
	os.WriteFile(stale, []byte("old"), 0o644)
	p.scan(context.Background())

	err := p.sync(context.Background())
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("sync err = %v, want a checksum mismatch for bad.jpg", err)
	}
	if _, e := os.Stat(stale); !os.IsNotExist(e) {
		t.Fatal("unused file not pruned")
	}
	st := p.Status().(Status)
	if st.Downloaded != 2 || st.ToDownload != 3 || st.Slides != 3 || st.Playing != "Lobby" {
		t.Fatalf("status = %+v", st)
	}
	// The loop: picture 10 s, video 20 s, web 30 s; bad.jpg is left out.
	cases := []struct {
		at   time.Duration
		typ  string
		left time.Duration
	}{
		{0, TypeImage, 10 * time.Second},
		{9 * time.Second, TypeImage, time.Second},
		{10 * time.Second, TypeVideo, 20 * time.Second},
		{35 * time.Second, TypeWeb, 25 * time.Second},
		{60 * time.Second, TypeImage, 10 * time.Second}, // round again
	}
	for _, c := range cases {
		n, ok := p.At(epoch.Add(c.at))
		if !ok || n.Type != c.typ || n.Left != c.left {
			t.Errorf("at %v: %+v ok=%v, want %s with %v left", c.at, n, ok, c.typ, c.left)
		}
	}
	n, _ := p.At(epoch.Add(5 * time.Second))
	if n.Next == nil || n.Next.Type != TypeVideo || n.Path == "" {
		t.Fatalf("now = %+v", n)
	}
	// Downloaded files survive a restart: a new Player finds them on disk.
	q := New(Options{Dir: dir, Probe: func(context.Context, string) (time.Duration, error) { return 20 * time.Second, nil }})
	q.Set(settings(t, s))
	q.scan(context.Background())
	if n, ok := q.At(epoch.Add(15 * time.Second)); !ok || n.Type != TypeVideo {
		t.Fatalf("after restart: %+v %v", n, ok)
	}
}

func TestNothingToPlay(t *testing.T) {
	p := New(Options{Dir: t.TempDir()})
	if _, ok := p.At(time.Now()); ok || p.Assigned() {
		t.Fatal("nothing assigned, but something plays")
	}
	// Assigned, but its only picture isn't downloaded yet.
	p.Set(settings(t, Settings{Playing: "p", Presentations: []Presentation{{ID: "p", Slides: []Slide{{Type: TypeImage, Content: "a.jpg", SHA256: sum("a")}}}}}))
	if _, ok := p.At(time.Now()); ok || !p.Assigned() {
		t.Fatal("should be assigned with nothing ready")
	}
}

func TestParseDuration(t *testing.T) {
	d, err := parseDuration("Properties:\n  Duration: 0:01:02.500000000\n  Seekable: yes\n")
	if err != nil || d != 62500*time.Millisecond {
		t.Fatalf("%v %v", d, err)
	}
	if _, err := parseDuration("nothing"); err == nil {
		t.Fatal("no error")
	}
}

// A video whose length can't be read and has no set time is skipped, and
// the status says so.
func TestVideoWithoutLength(t *testing.T) {
	f := &fakeFetch{files: map[string]string{"v.mp4": "v"}}
	p := New(Options{Dir: t.TempDir(), Fetch: f,
		Probe: func(context.Context, string) (time.Duration, error) { return 0, errors.New("no prober") }})
	p.Set(settings(t, Settings{Playing: "p", Presentations: []Presentation{{ID: "p", Name: "Lobby", Slides: []Slide{
		{Type: TypeVideo, Content: "v.mp4", SHA256: sum("v")},
		{Type: TypeWeb, URL: "https://example.org", Seconds: 30},
	}}}}))
	if err := p.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := p.Status().(Status)
	if st.Slides != 1 || (len(st.Problems) != 1 || !strings.Contains(st.Problems[0], "1 video slide(s) skipped")) {
		t.Fatalf("status = %+v", st)
	}
}

// The orchestrator's length for a video wins over the room's own reading.
func TestVideoLengthFromOrchestrator(t *testing.T) {
	f := &fakeFetch{files: map[string]string{"v.mp4": "v"}}
	p := New(Options{Dir: t.TempDir(), Fetch: f,
		Probe: func(context.Context, string) (time.Duration, error) { return 3 * time.Second, nil }})
	p.Set(settings(t, Settings{Playing: "p", Presentations: []Presentation{{ID: "p", Slides: []Slide{
		{Type: TypeVideo, Content: "v.mp4", SHA256: sum("v"), LengthMS: 15000},
		{Type: TypeWeb, URL: "https://example.org", Seconds: 30},
	}}}}))
	if err := p.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n, ok := p.At(epoch.Add(14 * time.Second)); !ok || n.Type != TypeVideo {
		t.Fatalf("at 14s: %+v %v, want the video", n, ok)
	}
	if n, _ := p.At(epoch.Add(16 * time.Second)); n.Type != TypeWeb {
		t.Fatalf("at 16s: %+v, want the web page", n)
	}
}
