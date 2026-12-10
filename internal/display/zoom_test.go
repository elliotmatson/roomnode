package display

import (
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/players"
	"github.com/elliotmatson/roomnode/internal/sources"
)

// The Web page's zoom applies to the page, never to the test pattern that
// the same player shows.
func TestWebZoomSkipsTestPattern(t *testing.T) {
	m := New(Options{PagesAddr: "127.0.0.1:6791"})
	s := DefaultSettings()
	s.WebZoom = 150
	ch, ok := m.DefaultPlayers(sources.KindWeb, s).(*players.Chromium)
	if !ok {
		t.Fatal("web player is not Chromium")
	}
	if a := strings.Join(ch.Args("https://example.com/"), " "); !strings.Contains(a, "--force-device-scale-factor=1.5") {
		t.Errorf("web page not zoomed: %s", a)
	}
	if a := strings.Join(ch.Args("http://127.0.0.1:6791/test/"), " "); strings.Contains(a, "scale-factor") {
		t.Errorf("test pattern zoomed: %s", a)
	}
}
