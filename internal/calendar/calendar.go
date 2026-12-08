// Package calendar reads an iCalendar (.ics) feed, such as a room's
// published Google, Outlook or Planning Center calendar, for the idle
// screen's "coming up" list.
package calendar

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/apognu/gocal"
)

// Event is one occurrence of a calendar event.
type Event struct {
	Title    string
	Start    time.Time
	End      time.Time
	AllDay   bool
	Location string
}

// Limits.
var (
	Every    = 5 * time.Minute  // how often the feed is read
	Ahead    = 48 * time.Hour   // how far ahead events are listed
	MaxBytes = int64(8 << 20)   // largest feed read
	Timeout  = 20 * time.Second // per fetch
)

// NormalizeURL checks a feed address and turns webcal:// into https://.
func NormalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || strings.ContainsAny(raw, " \n\r\t") {
		return "", errors.New("calendar address isn't valid: copy the calendar's iCal (.ics) link")
	}
	switch u.Scheme {
	case "webcal", "webcals":
		u.Scheme = "https"
	case "http", "https":
	default:
		return "", errors.New("calendar address must start with https://, http:// or webcal://")
	}
	return u.String(), nil
}

// Feed keeps the upcoming events of one calendar.
type Feed struct {
	// URL and Zone are read before each fetch; Zone is the IANA time zone
	// all-day events belong to ("" is UTC).
	URL    func() string
	Zone   func() string
	Client *http.Client
	Log    *slog.Logger
	Now    func() time.Time

	mu      sync.Mutex
	events  []Event
	lastURL string
	err     error
	wake    chan struct{}
}

// Run fetches the feed every few minutes until ctx ends.
func (f *Feed) Run(ctx context.Context) {
	f.init()
	t := time.NewTicker(Every)
	defer t.Stop()
	for {
		f.refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-f.wake:
		}
	}
}

// Changed asks for a fetch now (the address changed).
func (f *Feed) Changed() {
	f.init()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

func (f *Feed) init() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.wake == nil {
		f.wake = make(chan struct{}, 1)
	}
	if f.Client == nil {
		f.Client = &http.Client{Timeout: Timeout}
	}
	if f.Log == nil {
		f.Log = slog.Default()
	}
	if f.Now == nil {
		f.Now = time.Now
	}
}

// Upcoming returns events that haven't ended, soonest first, at most n.
func (f *Feed) Upcoming(n int) []Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Now == nil {
		return nil
	}
	now := f.Now()
	var out []Event
	for _, e := range f.events {
		if e.End.After(now) && e.Start.Before(now.Add(Ahead)) {
			out = append(out, e)
			if len(out) == n {
				break
			}
		}
	}
	return out
}

// Err is the last fetch's error, nil after a good fetch.
func (f *Feed) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func (f *Feed) refresh(ctx context.Context) {
	raw := ""
	if f.URL != nil {
		raw = f.URL()
	}
	u, err := NormalizeURL(raw)
	if u == "" || err != nil {
		f.mu.Lock()
		f.events, f.lastURL, f.err = nil, "", err
		f.mu.Unlock()
		return
	}
	loc := time.UTC
	if f.Zone != nil {
		if l, err := time.LoadLocation(f.Zone()); err == nil {
			loc = l
		}
	}
	evs, err := f.fetch(ctx, u, loc)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err != nil {
		f.err = err
		if f.lastURL != u {
			f.events = nil // don't show another calendar's events
		}
		f.Log.Warn("calendar not read", "err", err)
		return
	}
	f.events, f.lastURL, f.err = evs, u, nil
}

func (f *Feed) fetch(ctx context.Context, u string, loc *time.Location) ([]Event, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "roomnode-calendar")
	req.Header.Set("Accept", "text/calendar, */*;q=0.5")
	resp, err := f.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("calendar address answered %s", resp.Status)
	}
	return Parse(io.LimitReader(resp.Body, MaxBytes), f.Now(), loc)
}

// Parse reads events from an iCalendar document that overlap [now-1 day,
// now+Ahead], with recurring events expanded. All-day events are taken to
// be in loc.
func Parse(r io.Reader, now time.Time, loc *time.Location) ([]Event, error) {
	c := gocal.NewParser(r)
	start, end := now.Add(-24*time.Hour), now.Add(Ahead)
	c.Start, c.End = &start, &end
	c.AllDayEventsTZ = loc
	// Skip a broken event rather than the whole calendar.
	c.Strict.Mode = gocal.StrictModeFailEvent
	c.Duplicate.Mode = gocal.DuplicateModeKeepFirst
	if err := c.Parse(); err != nil {
		return nil, fmt.Errorf("calendar couldn't be read: %w", err)
	}
	var out []Event
	for _, e := range c.Events {
		if e.Start == nil || strings.EqualFold(e.Status, "CANCELLED") {
			continue
		}
		ev := Event{Title: oneLine(e.Summary), Start: *e.Start, Location: oneLine(e.Location),
			AllDay: strings.EqualFold(e.RawStart.Params["VALUE"], "DATE")}
		switch {
		case e.End != nil:
			ev.End = *e.End
		case e.Duration != nil:
			ev.End = ev.Start.Add(*e.Duration)
		case ev.AllDay:
			ev.End = ev.Start.AddDate(0, 0, 1)
		default:
			ev.End = ev.Start
		}
		if strings.EqualFold(e.Class, "PRIVATE") || strings.EqualFold(e.Class, "CONFIDENTIAL") {
			ev.Title, ev.Location = "Busy", ""
		}
		out = append(out, ev)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Start.Equal(out[j].Start) {
			return out[i].Start.Before(out[j].Start)
		}
		return out[i].AllDay && !out[j].AllDay
	})
	return out, nil
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
