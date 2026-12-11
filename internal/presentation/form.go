package presentation

import (
	"fmt"
	"net/url"
	"strconv"
)

// The schedule form is the same on the room's dashboard and the
// orchestrator: one fieldset per line, fields named s<N>.<field>, a
// sched_rows count, and a blank line at the end for adding one.

// WeekDays are the schedule's days, Monday first, as the form shows them.
var WeekDays = []struct{ Key, Label string }{
	{"mon", "Mon"}, {"tue", "Tue"}, {"wed", "Wed"}, {"thu", "Thu"}, {"fri", "Fri"}, {"sat", "Sat"}, {"sun", "Sun"},
}

// FormRow is one line of the schedule form.
type FormRow struct {
	Entry
	N     int
	Dated bool
	Day   map[string]bool
	Blank bool // the empty line for adding one
}

// FormRows is the schedule's lines plus a blank one.
func FormRows(entries []Entry) []FormRow {
	rows := make([]FormRow, 0, len(entries)+1)
	for i, e := range entries {
		r := FormRow{Entry: e, N: i, Dated: e.From != "", Day: map[string]bool{}}
		for _, d := range e.Days {
			r.Day[d] = true
		}
		rows = append(rows, r)
	}
	return append(rows, FormRow{N: len(entries), Day: map[string]bool{}, Blank: true})
}

// ParseForm reads the schedule's lines from a submitted form, dropping
// removed and blank ones and applying an Up or Down button ("move" =
// "up:N" or "down:N"). known are the presentations a line may play. A bad
// line is a *ScheduleError.
func ParseForm(f url.Values, known map[string]bool) ([]Entry, error) {
	rows, _ := strconv.Atoi(f.Get("sched_rows"))
	sched := []Entry{}
	moveDown := -1 // index in sched of a line moving down, until the next line
	for i := 0; i < rows && i <= maxEntries; i++ {
		k := func(name string) string { return fmt.Sprintf("s%d.%s", i, name) }
		if f.Get(k("remove")) != "" {
			continue
		}
		e := Entry{Start: f.Get(k("start")), End: f.Get(k("end")), Playing: f.Get(k("playing"))}
		if f.Get(k("kind")) == "dates" {
			e.From, e.To = f.Get(k("from")), f.Get(k("to"))
			if e.To == e.From {
				e.To = ""
			}
		} else {
			e.Days = f[k("days")]
		}
		if e.Start == "" && e.End == "" && e.From == "" && len(e.Days) == 0 {
			continue // the empty line
		}
		if err := e.Check(known); err != nil {
			return nil, &ScheduleError{Line: len(sched) + 1, Err: err}
		}
		if f.Get("move") == fmt.Sprintf("up:%d", i) && len(sched) > 0 {
			sched = append(sched[:len(sched)-1], e, sched[len(sched)-1])
			continue
		}
		if moveDown >= 0 && moveDown == len(sched)-1 {
			// The line before this one asked to go down: swap them.
			sched = append(sched[:moveDown], e, sched[moveDown])
			moveDown = -1
			continue
		}
		if f.Get("move") == fmt.Sprintf("down:%d", i) {
			moveDown = len(sched)
		}
		sched = append(sched, e)
	}
	if len(sched) > maxEntries {
		return nil, fmt.Errorf("a schedule can have %d lines at most", maxEntries)
	}
	return sched, nil
}
