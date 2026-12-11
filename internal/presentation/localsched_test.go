package presentation

import (
	"net/url"
	"path/filepath"
	"testing"
	"time"
)

func TestLocalSchedule(t *testing.T) {
	dir, state := t.TempDir(), filepath.Join(t.TempDir(), "local.json")
	// A Sunday, 08:00 UTC.
	now := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	opt := Options{Dir: dir, LocalPath: state, Now: func() time.Time { return now }}
	p := New(opt)
	lobby, _ := p.CreateLocal("Lobby")
	worship, _ := p.CreateLocal("Worship")
	stage := t.TempDir()
	p.AddPicture(lobby, picture(t, stage, "a.jpg", "a"), "a.jpg")
	p.AddPicture(worship, picture(t, stage, "b.jpg", "b"), "b.jpg")
	p.SetDefault(lobby)

	sun := Entry{Days: []string{"sun"}, Start: "09:00", End: "12:00", Playing: worship}
	if err := p.SetLocalSchedule([]Entry{{Days: []string{"sun"}, Start: "09:00", End: "12:00", Playing: "x"}}); err == nil {
		t.Fatal("accepted a presentation the room doesn't have")
	}
	if err := p.SetLocalSchedule([]Entry{sun}); err != nil {
		t.Fatal(err)
	}
	if got := p.PlayingID(); got != lobby {
		t.Fatalf("08:00 plays %q, want the default", got)
	}
	now = now.Add(90 * time.Minute)
	if got := p.PlayingID(); got != worship {
		t.Fatalf("09:30 plays %q, want Worship", got)
	}

	// The orchestrator choosing sets the room's schedule aside.
	if p.OrchestratorChooses() {
		t.Fatal("orchestrator chooses with nothing set")
	}

	// The week: Sunday has three spans, Monday one.
	week := p.LocalWeek(now)
	if len(week) != 7 || len(week[0].Spans) != 3 || week[0].Spans[1] != (Span{Start: 540, End: 720, Playing: worship}) {
		t.Fatalf("sunday: %+v", week[0].Spans)
	}
	if len(week[1].Spans) != 1 || week[1].Spans[0].Playing != lobby {
		t.Fatalf("monday: %+v", week[1].Spans)
	}

	// Kept across a restart; deleting a presentation drops its lines.
	q := New(opt)
	if s := q.LocalSchedule(); len(s) != 1 || s[0].Playing != worship {
		t.Fatalf("after restart: %+v", s)
	}
	q.DeleteLocal(worship)
	if s := q.LocalSchedule(); len(s) != 0 {
		t.Fatalf("after delete: %+v", s)
	}
}

func TestParseForm(t *testing.T) {
	known := map[string]bool{"a": true, "b": true}
	f := url.Values{
		"sched_rows": {"4"},
		"s0.kind":    {"weekly"}, "s0.days": {"mon", "tue"}, "s0.start": {"09:00"}, "s0.end": {"10:00"}, "s0.playing": {"a"},
		"s1.kind": {"dates"}, "s1.from": {"2026-12-24"}, "s1.to": {"2026-12-24"}, "s1.start": {"00:00"}, "s1.end": {"00:00"}, "s1.playing": {"b"},
		"s2.kind": {"weekly"}, "s2.days": {"sun"}, "s2.start": {"18:00"}, "s2.end": {"20:00"}, "s2.remove": {"1"},
		"s3.kind": {"weekly"}, // blank line
		"move":    {"down:0"},
	}
	got, err := ParseForm(f, known)
	if err != nil || len(got) != 2 || got[0].From != "2026-12-24" || got[0].To != "" || got[1].Playing != "a" {
		t.Fatalf("parse: %+v %v", got, err)
	}
	f.Set("s0.start", "")
	if _, err := ParseForm(f, known); err == nil {
		t.Fatal("accepted a line without a start")
	} else if se, ok := err.(*ScheduleError); !ok || se.Line != 1 {
		t.Fatalf("error: %v", err)
	}
	if rows := FormRows(got); len(rows) != 3 || !rows[2].Blank || !rows[0].Dated || !rows[1].Day["mon"] {
		t.Fatalf("rows: %+v", rows)
	}
}
