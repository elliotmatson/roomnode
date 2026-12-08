package calendar

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const ics = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\n" +
	"BEGIN:VEVENT\r\nUID:1\r\nDTSTAMP:20261201T000000Z\r\nSUMMARY:Staff prayer\r\nLOCATION:Chapel\r\nDTSTART:20261208T150000Z\r\nDTEND:20261208T160000Z\r\nRRULE:FREQ=DAILY;COUNT=5\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:2\r\nDTSTAMP:20261201T000000Z\r\nSUMMARY:Christmas setup\r\nDTSTART;VALUE=DATE:20261209\r\nDTEND;VALUE=DATE:20261210\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:3\r\nDTSTAMP:20261201T000000Z\r\nSUMMARY:Secret\r\nCLASS:PRIVATE\r\nDTSTART:20261208T200000Z\r\nDTEND:20261208T210000Z\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:4\r\nDTSTAMP:20261201T000000Z\r\nSUMMARY:Gone\r\nSTATUS:CANCELLED\r\nDTSTART:20261208T180000Z\r\nDTEND:20261208T190000Z\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:5\r\nDTSTAMP:20261201T000000Z\r\nSUMMARY:Next month\r\nDTSTART:20270108T180000Z\r\nDTEND:20270108T190000Z\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:6\r\nSUMMARY:No stamp\r\nDTSTART:20261208T170000Z\r\nEND:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

var now = time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)

func TestParse(t *testing.T) {
	chi, _ := time.LoadLocation("America/Chicago")
	evs, err := Parse(strings.NewReader(ics), now, chi)
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, e := range evs {
		titles = append(titles, e.Title)
	}
	got := strings.Join(titles, "|")
	// Daily prayer on the 8th and 9th (within 48h), the all-day event, the
	// private one as Busy; no cancelled or far-off events.
	if got != "Staff prayer|Busy|Christmas setup|Staff prayer" {
		t.Fatalf("events: %s", got)
	}
	for _, e := range evs {
		if e.Title == "Christmas setup" && (!e.AllDay || e.Start.Location().String() != "America/Chicago") {
			t.Fatalf("all-day: %+v", e)
		}
	}
}

func TestNormalizeURL(t *testing.T) {
	if u, err := NormalizeURL("webcal://example.com/a.ics"); err != nil || u != "https://example.com/a.ics" {
		t.Fatal(u, err)
	}
	if _, err := NormalizeURL("file:///etc/passwd"); err == nil {
		t.Fatal("file: accepted")
	}
	if u, err := NormalizeURL("  "); u != "" || err != nil {
		t.Fatal("blank")
	}
}

func TestFeed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(ics))
	}))
	defer srv.Close()
	f := &Feed{URL: func() string { return srv.URL }, Now: func() time.Time { return now }}
	f.init()
	f.refresh(context.Background())
	if up := f.Upcoming(2); len(up) != 2 || up[0].Title != "Staff prayer" || f.Err() != nil {
		t.Fatalf("upcoming %+v %v", up, f.Err())
	}
	f.URL = func() string { return "" }
	f.refresh(context.Background())
	if len(f.Upcoming(5)) != 0 {
		t.Fatal("cleared address should clear events")
	}
}
