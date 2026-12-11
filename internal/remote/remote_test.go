package remote

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/presentation"
	"github.com/elliotmatson/roomnode/internal/sources"
)

type sw struct{ shown []string }

func (s *sw) Show(src sources.Source) error { s.shown = append(s.shown, src.Name); return nil }
func (s *sw) Restart() error                { return nil }

func setup(t *testing.T) (*Controller, *presentation.Player, *sources.Manager) {
	t.Helper()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	p := presentation.New(presentation.Options{Dir: t.TempDir(), Now: func() time.Time { return now }})
	raw, _ := json.Marshal(presentation.Settings{Playing: "lobby", Presentations: []presentation.Presentation{
		{ID: "lobby", Name: "Lobby", Slides: []presentation.Slide{{Type: presentation.TypeWeb, URL: "https://a.example/", Seconds: 10}}},
		{ID: "worship", Name: "Worship", Slides: []presentation.Slide{{Type: presentation.TypeWeb, URL: "https://b.example/", Seconds: 10}}},
	}})
	if err := p.Set(raw); err != nil {
		t.Fatal(err)
	}
	m := sources.NewManager(&sw{})
	m.SetPresentation(true)
	return &Controller{Pres: p, Sources: m, Now: func() time.Time { return now }}, p, m
}

func TestPlayShowsPresentation(t *testing.T) {
	c, p, m := setup(t)
	m.Select("Web")
	if err := c.Do(Action{Action: "play", ID: "worship", Minutes: 30, By: "orchestrator"}); err != nil {
		t.Fatal(err)
	}
	if p.PlayingID() != "worship" || m.Status().Current != "Presentation" {
		t.Fatalf("playing %q on %q", p.PlayingID(), m.Status().Current)
	}
	if err := c.Do(Action{Action: "play", ID: "gone"}); err == nil {
		t.Fatal("played a presentation the room doesn't have")
	}
}

func TestBackToSchedule(t *testing.T) {
	c, p, m := setup(t)
	c.Do(Action{Action: "play", ID: "worship"})
	c.Do(Action{Action: "source", Source: "Web"})
	if m.Status().Current != "Web" {
		t.Fatalf("source: %q", m.Status().Current)
	}
	if err := c.Do(Action{Action: "schedule"}); err != nil {
		t.Fatal(err)
	}
	if p.PlayingID() != "lobby" || m.Status().Current != "Presentation" {
		t.Fatalf("back: playing %q on %q", p.PlayingID(), m.Status().Current)
	}
	if err := c.Do(Action{Action: "dance"}); err == nil {
		t.Fatal("unknown action accepted")
	}
}

func TestScheduleMayShow(t *testing.T) {
	for cur, want := range map[string]bool{"": true, "Idle": true, "Web": false, "AirPlay": false, "Presentation": false} {
		if ScheduleMayShow(cur) != want {
			t.Errorf("%q: want %v", cur, want)
		}
	}
}

func TestPhoneNeedsRemoteOn(t *testing.T) {
	c, _, _ := setup(t)
	if err := c.Do(Action{Action: "next", By: "link: Sam"}); err != ErrRemoteOff {
		t.Fatalf("remote off: %v", err)
	}
	c.Remote = &Settings{}
	if err := c.Remote.Set(json.RawMessage(`{"enabled":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Do(Action{Action: "next", By: "link: Sam"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Do(Action{Action: "next", By: "orchestrator"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Remote.Set(json.RawMessage(`{"enabled":true,"x":1}`)); err == nil {
		t.Fatal("unknown key accepted")
	}
}

func TestState(t *testing.T) {
	c, _, m := setup(t)
	m.Select("Presentation")
	st := c.State(time.UTC)
	if st.Playing != "Lobby" || len(st.Presentations) != 2 || st.Slide == nil || st.Slide.Label != "1 of 1 · a.example" {
		t.Fatalf("state: %+v slide %+v", st, st.Slide)
	}
	for _, s := range st.Sources {
		if s.Name == "Presentation" {
			t.Fatal("Presentation listed as a source; Play covers it")
		}
	}
	c.Do(Action{Action: "play", ID: "worship", Minutes: 30, By: "dashboard"})
	if st = c.State(time.UTC); st.Override == "" || !st.Back {
		t.Fatalf("override: %+v", st)
	}
}
