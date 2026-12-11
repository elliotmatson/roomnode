package presentation

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestPlaceholders(t *testing.T) {
	dir, state := t.TempDir(), filepath.Join(t.TempDir(), "local.json")
	now := epoch.Add(time.Hour)
	opt := Options{Dir: dir, LocalPath: state, Now: func() time.Time { return now }}
	p := New(opt)
	id, _ := p.CreateLocal("Lobby")
	stage := t.TempDir()
	if err := p.AddPlaceholder(id, "  "); err != ErrNote {
		t.Fatalf("blank note: %v", err)
	}
	p.AddPicture(id, picture(t, stage, "a.jpg", "a"), "a.jpg")
	if err := p.AddPlaceholder(id, "Christmas times"); err != nil {
		t.Fatal(err)
	}
	p.AddPicture(id, picture(t, stage, "c.jpg", "c"), "c.jpg")
	p.SetDefault(id)

	// The player skips it: two slides in the loop.
	pr, _ := p.Local(id)
	if len(pr.Slides) != 3 || len(p.readyLocked(&pr)) != 2 {
		t.Fatalf("slides %d, ready %d", len(pr.Slides), len(p.readyLocked(&pr)))
	}
	// A picture can only fill a placeholder.
	if err := p.FillPlaceholder(id, 0, picture(t, stage, "x.jpg", "x"), "x.jpg"); err != ErrNoSlide {
		t.Fatalf("filled a picture: %v", err)
	}
	// Kept across a restart.
	q := New(opt)
	q.scan(context.Background())
	if pr, _ := q.Local(id); len(pr.Slides) != 3 || pr.Slides[1].Type != TypePlaceholder || pr.Slides[1].Content != "Christmas times" {
		t.Fatalf("after restart: %+v", pr.Slides)
	}
	// Filled, it plays in its place.
	if err := q.FillPlaceholder(id, 1, picture(t, stage, "b.jpg", "b"), "b.jpg"); err != nil {
		t.Fatal(err)
	}
	pr, _ = q.Local(id)
	if pr.Slides[1].Type != TypeImage || pr.Slides[1].Content != "b.jpg" || len(q.readyLocked(&pr)) != 3 {
		t.Fatalf("filled: %+v", pr.Slides)
	}
}

func TestParseKeepsPlaceholders(t *testing.T) {
	s, err := Parse([]byte(`{"presentations":[{"id":"p","name":"P","slides":[{"type":"placeholder","content":"Soon","sha256":"x"}]}]}`))
	if err != nil || len(s.Presentations[0].Slides) != 1 || s.Presentations[0].Slides[0].SHA256 != "" {
		t.Fatalf("%+v %v", s, err)
	}
}
