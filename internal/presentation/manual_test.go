package presentation

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestManualAdvance(t *testing.T) {
	dir, state := t.TempDir(), filepath.Join(t.TempDir(), "local.json")
	now := epoch.Add(time.Hour)
	opt := Options{Dir: dir, LocalPath: state, StatePath: filepath.Join(t.TempDir(), "override.json"), Now: func() time.Time { return now }}
	p := New(opt)
	id, _ := p.CreateLocal("Talk")
	stage := t.TempDir()
	for _, n := range []string{"a", "b", "c"} {
		p.AddPicture(id, picture(t, stage, n+".jpg", n), n+".jpg")
	}
	if err := p.EditLocal(id, "Talk", 5, TransitionFade, AdvanceManual); err != nil {
		t.Fatal(err)
	}
	p.SetDefault(id)
	slide := func() (int, string) {
		t.Helper()
		n, ok := p.At(now)
		if !ok || !n.Manual || n.Left != 0 {
			t.Fatalf("at: %+v %v", n, ok)
		}
		return n.Index, n.Key
	}
	// Stays on the first slide however long it's been.
	if i, _ := slide(); i != 0 {
		t.Fatalf("start on %d", i)
	}
	now = now.Add(time.Hour)
	if i, _ := slide(); i != 0 {
		t.Fatalf("moved by itself to %d", i)
	}
	p.Next()
	p.Next()
	i, k := slide()
	if i != 2 {
		t.Fatalf("after two Nexts: %d", i)
	}
	now = now.Add(10 * time.Minute)
	if i2, k2 := slide(); i2 != 2 || k2 != k {
		t.Fatal("moved or restarted while waiting")
	}
	p.Next() // wraps
	if i, _ := slide(); i != 0 {
		t.Fatalf("wrap: %d", i)
	}
	p.Previous()
	if i, _ := slide(); i != 2 {
		t.Fatalf("previous wraps back: %d", i)
	}
	// Kept across a restart.
	q := New(opt)
	q.scan(context.Background())
	if n, _ := q.At(now); n.Index != 2 {
		t.Fatalf("after restart: %d", n.Index)
	}
	// Pause holds a video's place; the slide stays.
	p.Pause()
	if n, _ := p.At(now); !n.Paused || n.Index != 2 {
		t.Fatalf("pause: %+v", n)
	}
	p.Resume()
	// Back to schedule starts again at the first slide.
	p.BackToSchedule()
	if i, _ := slide(); i != 0 {
		t.Fatalf("after Back to schedule: %d", i)
	}
}
