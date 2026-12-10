package presentation

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func sched(entries ...Entry) Settings {
	return Settings{Playing: "lobby", Schedule: entries, Presentations: []Presentation{
		{ID: "lobby", Name: "Lobby"}, {ID: "worship", Name: "Worship"}, {ID: "youth", Name: "Youth"}, {ID: "xmas", Name: "Christmas"},
	}}
}

// at builds a local time in Chicago; 2026-12-06 is a Sunday.
func chi(t *testing.T, s string) time.Time {
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip("no tzdata")
	}
	v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestScheduled(t *testing.T) {
	s := sched(
		Entry{Days: []string{"sun"}, Start: "08:00", End: "12:30", Playing: "worship"},
		Entry{Days: []string{"wed"}, Start: "22:00", End: "02:00", Playing: "youth"}, // past midnight
		Entry{Days: []string{"sun"}, Start: "08:00", End: "23:00", Playing: "lobby"}, // lower in the list: loses
		Entry{From: "2026-12-24", Start: "15:00", End: "23:00", Playing: "xmas"},
		Entry{From: "2026-12-25", To: "2026-12-26", Start: "00:00", End: "00:00", Playing: ""}, // whole days, nothing
		Entry{From: "2026-12-06", Start: "11:00", End: "12:00", Playing: "xmas"},               // dated beats weekly
	)
	cases := []struct{ at, want string }{
		{"2026-12-06 07:59", "lobby"},
		{"2026-12-06 08:00", "worship"},
		{"2026-12-06 11:30", "xmas"},
		{"2026-12-06 12:29", "worship"},
		{"2026-12-06 12:30", "lobby"},
		{"2026-12-09 21:59", "lobby"},
		{"2026-12-09 23:00", "youth"},
		{"2026-12-10 01:59", "youth"}, // Thursday morning, from Wednesday night
		{"2026-12-10 02:00", "lobby"},
		{"2026-12-24 15:00", "xmas"},
		{"2026-12-25 09:00", ""},
		{"2026-12-26 23:59", ""},
		{"2026-12-27 00:00", "lobby"}, // also a Sunday, but before 08:00
		{"2026-12-27 08:00", "worship"},
	}
	for _, c := range cases {
		if got := s.scheduled(chi(t, c.at)); got != c.want {
			t.Errorf("%s: %q, want %q", c.at, got, c.want)
		}
	}
	at, id, ok := s.nextChange(chi(t, "2026-12-06 07:00"))
	if !ok || id != "worship" || !at.Equal(chi(t, "2026-12-06 08:00")) {
		t.Errorf("next from 07:00 = %v %q %v", at, id, ok)
	}
	at, id, _ = s.nextChange(chi(t, "2026-12-09 23:00"))
	if id != "lobby" || !at.Equal(chi(t, "2026-12-10 02:00")) {
		t.Errorf("next from Wednesday night = %v %q", at, id)
	}
	if _, _, ok := sched().nextChange(chi(t, "2026-12-06 07:00")); ok {
		t.Error("no schedule, but a change")
	}
}

func TestParseSchedule(t *testing.T) {
	bad := []Entry{
		{Days: []string{"sun"}, Start: "8:00", End: "12:00"},
		{Days: []string{"sunday"}, Start: "08:00", End: "12:00"},
		{Start: "08:00", End: "12:00"},
		{Days: []string{"sun"}, From: "2026-12-24", Start: "08:00", End: "12:00"},
		{From: "2026-12-24", To: "2026-12-23", Start: "08:00", End: "12:00"},
		{From: "2026-02-30", Start: "08:00", End: "12:00"},
		{Days: []string{"sun"}, Start: "08:00", End: "12:00", Playing: "nope"},
		{Days: []string{"sun"}, Start: "24:00", End: "12:00"},
	}
	for _, e := range bad {
		b, _ := json.Marshal(sched(e))
		if _, err := Parse(b); err == nil {
			t.Errorf("accepted %+v", e)
		}
	}
	b, _ := json.Marshal(sched(Entry{Days: []string{"sun", "sat"}, Start: "08:00", End: "12:00", Playing: "worship"}))
	if _, err := Parse(b); err != nil {
		t.Fatal(err)
	}
}

// The player follows the schedule in the room's time zone, and the
// Presentation source stays listed while the schedule plays nothing.
func TestPlayerSchedule(t *testing.T) {
	now := chi(t, "2026-12-06 07:59").UTC()
	p := New(Options{Dir: t.TempDir(), Zone: func() string { return "America/Chicago" }, Now: func() time.Time { return now }})
	s := sched(Entry{Days: []string{"sun"}, Start: "08:00", End: "12:30", Playing: "worship"})
	s.Playing = ""
	p.Set(settings(t, s))
	if p.PlayingID() != "" || !p.Assigned() {
		t.Fatalf("before: %q %v", p.PlayingID(), p.Assigned())
	}
	st := p.Status().(Status)
	if st.Next != "Worship" || !strings.HasPrefix(st.NextAt, "2026-12-06T08:00:00-06:00") {
		t.Fatalf("status = %+v", st)
	}
	now = now.Add(2 * time.Minute)
	if p.PlayingID() != "worship" {
		t.Fatalf("at 08:01: %q", p.PlayingID())
	}
	if st := p.Status().(Status); st.Playing != "Worship" || st.Next != "Nothing" {
		t.Fatalf("status = %+v", st)
	}
}

// With an untrusted clock the schedule is ignored until the clock is set.
func TestScheduleWaitsForClock(t *testing.T) {
	now := chi(t, "2026-12-06 09:00").UTC()
	ok := false
	p := New(Options{Dir: t.TempDir(), Zone: func() string { return "America/Chicago" }, Now: func() time.Time { return now }, ClockOK: func() bool { return ok }})
	p.Set(settings(t, sched(Entry{Days: []string{"sun"}, Start: "08:00", End: "12:30", Playing: "worship"})))
	if id := p.PlayingID(); id != "lobby" {
		t.Fatalf("unset clock plays %q", id)
	}
	if st := p.Status().(Status); st.Next != "" || !strings.Contains(st.Error, "clock") {
		t.Fatalf("status = %+v", st)
	}
	ok = true
	if id := p.PlayingID(); id != "worship" {
		t.Fatalf("set clock plays %q", id)
	}
}
