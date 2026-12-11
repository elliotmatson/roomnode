package presentation

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"time"
)

// Entry is one line of a schedule: a presentation (or nothing) for a time
// of day, either on days of the week or on a range of dates. Times are the
// room's local time. An end at or before the start runs past midnight;
// start and end both "00:00" is the whole day.
type Entry struct {
	Days    []string `json:"days,omitempty"` // "mon".."sun"; weekly entries
	From    string   `json:"from,omitempty"` // YYYY-MM-DD; dated entries
	To      string   `json:"to,omitempty"`   // YYYY-MM-DD, default From
	Start   string   `json:"start"`          // HH:MM
	End     string   `json:"end"`            // HH:MM
	Playing string   `json:"playing"`        // presentation ID; "" for nothing
}

// maxEntries bounds a schedule's length.
const maxEntries = 200

var (
	dayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"} // time.Weekday order
	hhmmRE   = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
)

func (e Entry) dated() bool { return e.From != "" }

// Check validates an entry; ids are the presentations it may play. The
// error reads after "entry N", as in "entry 2 has no days or dates".
func (e Entry) Check(ids map[string]bool) error {
	if !hhmmRE.MatchString(e.Start) || !hhmmRE.MatchString(e.End) {
		return fmt.Errorf("needs a start and end time (HH:MM)")
	}
	if e.Playing != "" && !ids[e.Playing] {
		return fmt.Errorf("plays a presentation that no longer exists")
	}
	if e.dated() {
		if len(e.Days) > 0 {
			return fmt.Errorf("has both days and dates")
		}
		from, err := time.Parse(time.DateOnly, e.From)
		if err != nil {
			return fmt.Errorf("has a bad date %q", e.From)
		}
		if e.To != "" {
			to, err := time.Parse(time.DateOnly, e.To)
			if err != nil {
				return fmt.Errorf("has a bad date %q", e.To)
			}
			if to.Before(from) {
				return fmt.Errorf("ends before it starts")
			}
		}
		return nil
	}
	if e.To != "" {
		return fmt.Errorf("has an end date but no start date")
	}
	if len(e.Days) == 0 {
		return fmt.Errorf("has no days or dates")
	}
	for _, d := range e.Days {
		if !slices.Contains(dayNames, d) {
			return fmt.Errorf("has a bad day %q", d)
		}
	}
	return nil
}

func minutes(hhmm string) int {
	return int(hhmm[0]-'0')*600 + int(hhmm[1]-'0')*60 + int(hhmm[3]-'0')*10 + int(hhmm[4]-'0')
}

// onDay says whether the entry is set for the calendar day d (any time on
// it, local).
func (e Entry) onDay(d time.Time) bool {
	if e.dated() {
		day := d.Format(time.DateOnly)
		to := e.To
		if to == "" {
			to = e.From
		}
		return day >= e.From && day <= to
	}
	return slices.Contains(e.Days, dayNames[d.Weekday()])
}

// active says whether the entry covers the local time t.
func (e Entry) active(t time.Time) bool {
	start, end := minutes(e.Start), minutes(e.End)
	now := t.Hour()*60 + t.Minute()
	if start == end && start == 0 {
		return e.onDay(t)
	}
	if start < end {
		return e.onDay(t) && now >= start && now < end
	}
	// Past midnight: the evening part today, or the morning part of an
	// entry that started yesterday.
	return (e.onDay(t) && now >= start) || (e.onDay(t.AddDate(0, 0, -1)) && now < end)
}

// scheduled returns the presentation ID the settings play at local time t:
// dated entries first, then weekly ones, each in list order, then Playing.
func (s Settings) scheduled(t time.Time) string {
	for _, dated := range []bool{true, false} {
		for _, e := range s.Schedule {
			if e.dated() == dated && e.active(t) {
				return e.Playing
			}
		}
	}
	return s.Playing
}

// nextChange returns when, after t, what plays next changes, and what
// plays then. ok is false when nothing changes within eight days.
func (s Settings) nextChange(t time.Time) (at time.Time, id string, ok bool) {
	if len(s.Schedule) == 0 {
		return time.Time{}, "", false
	}
	now := s.scheduled(t)
	// Every entry's start and end on each of the coming days, in order.
	var marks []time.Time
	y, m, d := t.Date()
	for i := 0; i <= 8; i++ {
		for _, e := range s.Schedule {
			for _, hm := range []string{e.Start, e.End} {
				mm := minutes(hm)
				c := time.Date(y, m, d+i, mm/60, mm%60, 0, 0, t.Location())
				if c.After(t) {
					marks = append(marks, c)
				}
			}
		}
	}
	sort.Slice(marks, func(i, j int) bool { return marks[i].Before(marks[j]) })
	for _, c := range marks {
		if got := s.scheduled(c); got != now {
			return c, got, true
		}
	}
	return time.Time{}, "", false
}

// Span is a stretch of a day and what plays in it ("" for nothing).
// Start and End are minutes from midnight; End is at most 1440.
type Span struct {
	Start, End int
	Playing    string
}

// DaySpans is one day of a schedule.
type DaySpans struct {
	Day   time.Time
	Spans []Span
}

// day returns what the settings play over the calendar day d (local
// midnight), in order, joined where the same thing plays on.
func (s Settings) day(d time.Time) []Span {
	cuts := []int{0, 1440}
	for _, e := range s.Schedule {
		cuts = append(cuts, minutes(e.Start), minutes(e.End))
	}
	sort.Ints(cuts)
	cuts = slices.Compact(cuts)
	var out []Span
	for i := 0; i+1 < len(cuts); i++ {
		a, b := cuts[i], cuts[i+1]
		id := s.scheduled(time.Date(d.Year(), d.Month(), d.Day(), a/60, a%60, 0, 0, d.Location()))
		if n := len(out); n > 0 && out[n-1].Playing == id {
			out[n-1].End = b
			continue
		}
		out = append(out, Span{Start: a, End: b, Playing: id})
	}
	return out
}

// anyPlays says whether the settings ever play something.
func (s Settings) anyPlays() bool {
	if s.Playing != "" {
		return true
	}
	for _, e := range s.Schedule {
		if e.Playing != "" {
			return true
		}
	}
	return false
}
