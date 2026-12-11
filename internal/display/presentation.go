package display

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"time"

	"github.com/elliotmatson/roomnode/internal/presentation"
	"github.com/elliotmatson/roomnode/internal/sources"
)

// Presentation is what the display needs from the assigned presentation
// (*presentation.Player).
type Presentation interface {
	At(t time.Time) (presentation.Now, bool)
	MediaPath(sha256 string) (string, bool)
	// StreamProblem: the page couldn't play a stream (msg), or plays it ("").
	StreamProblem(url, msg string)
}

// resolve turns the Presentation source into what shows the slide on
// screen at now, and how long until the next slide: its own page for
// pictures and videos, the Web player for a web page, the NDI player for
// an NDI source. With nothing ready to play it shows the idle screen.
// Other sources are returned as they are. Caller holds m.mu.
func (m *Manager) resolve(src sources.Source, now time.Time) (sources.Source, time.Duration) {
	if src.Kind != sources.KindPresentation {
		return src, 0
	}
	if m.opt.Presentation == nil {
		return builtin["Idle"], 0
	}
	n, ok := m.opt.Presentation.At(now)
	if !ok {
		return builtin["Idle"], 0
	}
	out := sources.Source{Name: src.Name, Kind: sources.KindPresentation}
	switch n.Type {
	case presentation.TypeWeb:
		out.Kind, out.Target = sources.KindWeb, n.URL
	case presentation.TypeNDI:
		out.Kind, out.Target = sources.KindNDI, n.Source
	}
	if n.Paused {
		return out, 0 // held: Resume or Next nudges the display
	}
	return out, n.Left
}

// PresentationChanged rechecks the screen: the presentation's settings or
// downloaded media changed.
func (m *Manager) PresentationChanged() { m.nudge() }

// sameSource reports whether a and b show the same thing: a presentation's
// slides all share its name.
func sameSource(a, b sources.Source) bool {
	return a.Name == b.Name && a.Kind == b.Kind && a.Target == b.Target
}

func sourceKey(s sources.Source) string {
	return s.Name + "\x00" + string(s.Kind) + "\x00" + s.Target
}

//go:embed presentation.html
var presentationHTML string

// slideJSON is a slide as the presentation page sees it.
type slideJSON struct {
	Type  string `json:"type"`
	Media string `json:"media,omitempty"` // local URL of a picture or video
	Fit   string `json:"fit,omitempty"`   // presentation.Fit*
}

// presentationStream takes the page's word on a stream: {"url", "error"},
// error "" when it plays. JSON only, so a web page elsewhere can't post
// here without a preflight this server doesn't answer.
func (m *Manager) presentationStream(w http.ResponseWriter, r *http.Request) {
	if m.opt.Presentation == nil || r.Header.Get("Content-Type") != "application/json" {
		http.Error(w, "no", http.StatusBadRequest)
		return
	}
	var in struct{ URL, Error string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil || in.URL == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// Only a stream the presentation has: nothing else gets recorded.
	if n, ok := m.opt.Presentation.At(m.opt.Now()); !ok || n.Type != presentation.TypeStream || n.URL != in.URL {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	m.opt.Presentation.StreamProblem(in.URL, in.Error)
	w.WriteHeader(http.StatusNoContent)
}

func mediaURL(it presentation.Item) string {
	if it.Type != presentation.TypeImage && it.Type != presentation.TypeVideo {
		return ""
	}
	return "/presentation/media/" + it.SHA256
}

// presentationNow tells the presentation page which slide is on screen.
// An empty object: nothing to play.
func (m *Manager) presentationNow(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if m.opt.Presentation == nil {
		writeJSON(w, map[string]any{})
		return
	}
	n, ok := m.opt.Presentation.At(m.opt.Now())
	if !ok {
		writeJSON(w, map[string]any{})
		return
	}
	out := map[string]any{
		"key":        n.Key,
		"type":       n.Type,
		"media":      mediaURL(n.Item),
		"elapsed_ms": n.Elapsed.Milliseconds(),
		"left_ms":    n.Left.Milliseconds(),
		"paused":     n.Paused,
		"transition": n.Transition,
		"fit":        n.Fit,
	}
	if n.Type == presentation.TypeStream {
		out["stream"] = n.URL
		out["sound"] = n.Sound
	}
	if n.Next != nil {
		out["next"] = slideJSON{Type: n.Next.Type, Media: mediaURL(*n.Next), Fit: n.Next.Fit}
	}
	writeJSON(w, out)
}

// presentationMedia serves a downloaded picture or video by checksum.
func (m *Manager) presentationMedia(w http.ResponseWriter, r *http.Request) {
	if m.opt.Presentation == nil {
		http.NotFound(w, r)
		return
	}
	path, ok := m.opt.Presentation.MediaPath(r.PathValue("sum"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, path)
}
