// Package remoteui is the phone remote's page (docs/design/remote.md),
// shared by the room (served at /remote/, for paired phones) and the
// orchestrator (served at /r/, for remote links), and the JSON both
// servers answer with. The page uses relative addresses (api/state,
// remote.js), so it works under either prefix.
package remoteui

import (
	"embed"
	"net/http"
	"strings"
	"time"
)

//go:embed static
var files embed.FS

// Page is the phone page's HTML.
func Page() []byte {
	b, _ := files.ReadFile("static/index.html")
	return b
}

// CSP is the Content-Security-Policy for the page and its API.
const CSP = "default-src 'self'; img-src 'self'; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; form-action 'none'; base-uri 'none'"

// Headers sets the headers every remote response gets.
func Headers(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", CSP)
}

// ServePage writes the page.
func ServePage(w http.ResponseWriter) {
	Headers(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(Page())
}

// ServeAsset serves remote.js or remote.css; false if name is neither.
func ServeAsset(w http.ResponseWriter, name string) bool {
	ctype := map[string]string{"remote.js": "text/javascript; charset=utf-8", "remote.css": "text/css; charset=utf-8"}[name]
	if ctype == "" {
		return false
	}
	b, err := files.ReadFile("static/" + name)
	if err != nil {
		return false
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(b)
	return true
}

// State is what GET api/state answers.
type State struct {
	Room          string   `json:"room"`
	Live          bool     `json:"live"` // the room is reachable (always true on the room)
	Can           bool     `json:"can"`  // the room's software takes remote commands
	Source        string   `json:"source"`
	Sources       []Source `json:"sources"`
	Playing       string   `json:"playing,omitempty"` // presentation name
	Paused        bool     `json:"paused,omitempty"`
	Override      string   `json:"override,omitempty"` // "Welcome, from Sam's link, until 10:00"
	Back          bool     `json:"back,omitempty"`     // differs from the schedule
	Presentations []Pres   `json:"presentations"`
	Slide         *Slide   `json:"slide,omitempty"`
	Next          *Slide   `json:"next,omitempty"`
	Until         string   `json:"until,omitempty"` // when access ends, in words
	Preview       bool     `json:"preview,omitempty"`
	// Rooms: for a link to several rooms, every room it reaches; RoomID is
	// the one this state is for. The page sends it back as ?room= and in
	// Request.Room.
	Rooms  []Room `json:"rooms,omitempty"`
	RoomID string `json:"room_id,omitempty"`
}

// Room is a room a group link reaches.
type Room struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Playing string `json:"playing,omitempty"` // what's on screen, in words
	Live    bool   `json:"live"`
}

// Source is one source the phone can pick.
type Source struct {
	Name  string `json:"name"`
	Label string `json:"label"` // its kind, in words
}

// Pres is a presentation the phone can play.
type Pres struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Slide is the slide on screen, or the next one.
type Slide struct {
	Label  string `json:"label"`           // "Picture 3 of 8", "Web: example.org"
	Thumb  string `json:"thumb,omitempty"` // relative URL of a picture
	Number int    `json:"number"`          // 1-based, in what plays
	Count  int    `json:"count"`
}

// KindLabel names a kind of source.
func KindLabel(kind string) string {
	switch kind {
	case "ndi":
		return "NDI video"
	case "airplay":
		return "Phones and Macs"
	case "web":
		return "Web page"
	case "slides", "presentation":
		return "Slideshow"
	case "idle":
		return "Clock and message"
	case "hdmi":
		return "HDMI input"
	}
	return kind
}

// ByText turns who asked ("link: Sam", "phone", "dashboard") into words.
func ByText(by string) string {
	switch {
	case by == "link":
		return "a remote link"
	case strings.HasPrefix(by, "link: "):
		return strings.TrimPrefix(by, "link: ") + "'s link"
	case by == "phone":
		return "a phone"
	}
	return by
}

// OverrideText describes what plays instead of the schedule: "Welcome,
// from Sam's link, until 10:00". until is RFC 3339 or "".
func OverrideText(what, by, until string, zone *time.Location) string {
	if what == "" {
		return ""
	}
	out := what
	if by != "" {
		out += ", from " + ByText(by)
	}
	if t, err := time.Parse(time.RFC3339, until); err == nil {
		if zone != nil {
			t = t.In(zone)
		}
		out += ", until " + t.Format("15:04")
	}
	return out
}

// UntilText says when access ends: "Until the end of today" or
// "Until 16:30".
func UntilText(end, now time.Time, zone *time.Location) string {
	if zone == nil {
		zone = time.Local
	}
	e, n := end.In(zone), now.In(zone)
	y, m, d := n.Date()
	if e.Equal(time.Date(y, m, d+1, 0, 0, 0, 0, zone)) {
		return "Until the end of today"
	}
	if ey, em, ed := e.Date(); ey == y && em == m && ed == d {
		return "Until " + e.Format("15:04")
	}
	return "Until " + e.Format("Mon 15:04")
}

// EndOfDay is midnight after now in zone.
func EndOfDay(now time.Time, zone *time.Location) time.Time {
	if zone == nil {
		zone = time.Local
	}
	t := now.In(zone)
	return time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, zone)
}

// Request is the body of POST api/do.
type Request struct {
	Action string `json:"action"` // next, previous, pause, resume, play, source, schedule
	ID     string `json:"id,omitempty"`
	For    string `json:"for,omitempty"` // minutes, "next" (schedule's next change) or "0"
	Source string `json:"source,omitempty"`
	Room   string `json:"room,omitempty"` // for a group link: which room
}

// Actions are the actions a phone may ask for.
var Actions = map[string]bool{"next": true, "previous": true, "pause": true, "resume": true, "play": true, "source": true, "schedule": true}
