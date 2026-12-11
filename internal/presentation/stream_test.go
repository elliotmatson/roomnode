package presentation

import (
	"strings"
	"testing"
	"time"
)

func TestStreams(t *testing.T) {
	if _, err := Parse([]byte(`{"presentations":[{"id":"p","name":"P","slides":[{"type":"stream","url":"ftp://x/live.m3u8"}]}]}`)); err == nil {
		t.Fatal("an ftp stream was accepted")
	}
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	p := New(Options{Now: func() time.Time { return now }})
	id, _ := p.CreateLocal("Lobby")
	if err := p.AddStream(id, "not a url"); err != ErrStreamURL {
		t.Fatalf("bad address: %v", err)
	}
	const u = "https://live.example/hls/live.m3u8"
	if err := p.AddStream(id, " "+u+" "); err != nil {
		t.Fatal(err)
	}
	p.SetDefault(id)
	n, ok := p.At(now)
	if !ok || n.Type != TypeStream || n.URL != u || n.Duration != ImageSeconds*time.Second {
		t.Fatalf("now: %+v %v", n, ok)
	}
	p.StreamProblem(u, "network error")
	problems := func() []string { return p.Status().(Status).Problems }
	if got := problems(); len(got) != 1 || got[0] != "Can't play the stream from live.example: network error." {
		t.Fatalf("problems: %q", got)
	}
	p.StreamProblem(u, "")
	if got := problems(); len(got) != 0 {
		t.Fatalf("cleared: %q", got)
	}
	// Trouble no one repeats is forgotten.
	p.StreamProblem(u, "network error")
	now = now.Add(3 * time.Minute)
	if got := problems(); len(got) != 0 || strings.Contains(strings.Join(got, ""), "stream") {
		t.Fatalf("stale: %q", got)
	}
}
