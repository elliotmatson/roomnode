package presentation

import (
	"path/filepath"
	"testing"
	"time"
)

// loopPlayer plays "lobby": three 10 s web slides, so the loop is 30 s.
func loopPlayer(t *testing.T, now *time.Time, state string) *Player {
	t.Helper()
	p := New(Options{Dir: t.TempDir(), StatePath: state, Now: func() time.Time { return *now }})
	s := sched()
	s.Presentations[0].Slides = []Slide{
		{Type: TypeWeb, URL: "https://a.example/", Seconds: 10},
		{Type: TypeWeb, URL: "https://b.example/", Seconds: 10},
		{Type: TypeWeb, URL: "https://c.example/", Seconds: 10},
	}
	s.Presentations[1].Slides = []Slide{{Type: TypeWeb, URL: "https://worship.example/", Seconds: 10}}
	if err := p.Set(settings(t, s)); err != nil {
		t.Fatal(err)
	}
	return p
}

func slideURL(t *testing.T, p *Player, now time.Time) string {
	t.Helper()
	n, ok := p.At(now)
	if !ok {
		return ""
	}
	return n.URL
}

func TestNextPreviousPause(t *testing.T) {
	now := epoch.Add(time.Hour + 2*time.Second) // 2 s into slide a
	p := loopPlayer(t, &now, "")
	if u := slideURL(t, p, now); u != "https://a.example/" {
		t.Fatalf("start: %s", u)
	}
	p.Next()
	if u := slideURL(t, p, now); u != "https://b.example/" {
		t.Fatalf("after Next: %s", u)
	}
	now = now.Add(5 * time.Second) // 5 s into b
	p.Previous()                   // more than 3 s in: start of b
	if n, _ := p.At(now); n.URL != "https://b.example/" || n.Elapsed > 10*time.Millisecond {
		t.Fatalf("Previous late in a slide: %s at %v", n.URL, n.Elapsed)
	}
	p.Previous() // at its start: back to a
	if u := slideURL(t, p, now); u != "https://a.example/" {
		t.Fatalf("Previous at the start: %s", u)
	}
	p.Pause()
	now = now.Add(time.Minute)
	if n, _ := p.At(now); n.URL != "https://a.example/" || !n.Paused {
		t.Fatalf("paused: %+v", n)
	}
	p.Next() // works while paused
	if n, _ := p.At(now); n.URL != "https://b.example/" || !n.Paused {
		t.Fatalf("Next while paused: %+v", n)
	}
	p.Resume()
	now = now.Add(10 * time.Second)
	if u := slideURL(t, p, now); u != "https://c.example/" {
		t.Fatalf("resumed: %s", u)
	}
	if st := p.Status().(Status); !st.OwnPlace {
		t.Fatalf("status = %+v", st)
	}
	p.BackToSchedule()
	if u := slideURL(t, p, epoch.Add(time.Hour)); u != "https://a.example/" {
		t.Fatalf("back to shared timing: %s", u)
	}
}

func TestPlayOverride(t *testing.T) {
	now := epoch.Add(time.Hour)
	state := filepath.Join(t.TempDir(), "override.json")
	p := loopPlayer(t, &now, state)
	if err := p.Play("nope", time.Time{}, "test"); err != ErrUnknownPresentation {
		t.Fatalf("unknown: %v", err)
	}
	p.Play("worship", now.Add(30*time.Minute), "link: Sam")
	if p.PlayingID() != "worship" {
		t.Fatalf("override: %q", p.PlayingID())
	}
	if st := p.Status().(Status); st.Override != "Worship" || st.By != "link: Sam" || st.Until == "" {
		t.Fatalf("status = %+v", st)
	}
	// Kept across a restart.
	q := loopPlayer(t, &now, state)
	if q.PlayingID() != "worship" || !q.Overridden() {
		t.Fatalf("after restart: %q", q.PlayingID())
	}
	// Runs out by itself.
	now = now.Add(31 * time.Minute)
	q.mu.Lock()
	q.expireLocked(now)
	q.mu.Unlock()
	if q.PlayingID() != "lobby" || q.Overridden() {
		t.Fatalf("after it ran out: %q", q.PlayingID())
	}
	// Nothing, until changed.
	q.Play("", time.Time{}, "dashboard")
	if q.PlayingID() != "" {
		t.Fatalf("nothing: %q", q.PlayingID())
	}
	if err := q.Next(); err != ErrNothingPlaying {
		t.Fatalf("Next with nothing: %v", err)
	}
	q.BackToSchedule()
	if q.PlayingID() != "lobby" {
		t.Fatalf("back: %q", q.PlayingID())
	}
}
