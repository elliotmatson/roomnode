package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/remote"
)

// presSection is a "presentation" section with a fixed status.
type presSection struct{ st map[string]any }

func (p *presSection) Name() string                  { return "presentation" }
func (p *presSection) Title() string                 { return "Presentation" }
func (p *presSection) Status() any                   { return p.st }
func (p *presSection) Get() any                      { return map[string]any{} }
func (p *presSection) Set(raw json.RawMessage) error { return nil }

func TestPresentationControls(t *testing.T) {
	pres := &presSection{st: map[string]any{"playing": "Lobby", "slides": 3, "to_download": 0}}
	var got []remote.Action
	e := newEnv(t, func(e *env, o *Options) {
		if err := o.Store.Register(pres); err != nil {
			t.Fatal(err)
		}
		o.Remote = func(a remote.Action) error { got = append(got, a); return nil }
	})
	csrf := e.setupAndLogin()
	e.src.SetPresentation(true)
	e.src.Select("Presentation")

	_, body := e.do("GET", "/", nil, nil)
	for _, want := range []string{`value="previous"`, `value="pause"`, `value="next"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("no %s button", want)
		}
	}
	if strings.Contains(body, `value="schedule"`) {
		t.Fatal("Back to schedule shown while following the schedule")
	}

	resp, _ := e.postForm("/presentation", url.Values{"csrf_token": {csrf}, "action": {"next"}})
	if resp.StatusCode != http.StatusSeeOther || len(got) != 1 || got[0].Action != "next" || got[0].By != "dashboard" {
		t.Fatalf("next: %d %+v", resp.StatusCode, got)
	}
	if resp, _ := e.postForm("/presentation", url.Values{"csrf_token": {csrf}, "action": {"play"}}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("play from the card: %d", resp.StatusCode)
	}

	// Paused, on a source picked by hand: Resume and Back to schedule.
	pres.st["paused"] = true
	e.src.Select("Idle")
	e.src.Select("Web")
	_, body = e.do("GET", "/", nil, nil)
	if !strings.Contains(body, `value="resume"`) || !strings.Contains(body, `value="schedule"`) || !strings.Contains(body, "Lobby, paused") {
		t.Fatal("paused card: want Resume, Back to schedule and \"Lobby, paused\"")
	}
}
