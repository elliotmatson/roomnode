package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/audio"
)

func TestSoundLevel(t *testing.T) {
	e := newEnv(t, func(e *env, o *Options) {
		o.Level = func() audio.Level { return audio.Level{Left: -12.5, Right: -60, Live: true} }
	})
	e.setupAndLogin()
	resp, body := e.do("GET", "/api/audio/level", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("level: %d %s", resp.StatusCode, body)
	}
	var l audio.Level
	if err := json.Unmarshal([]byte(body), &l); err != nil || l.Left != -12.5 || !l.Live {
		t.Errorf("level %s (%v)", body, err)
	}
	for _, path := range []string{"/"} {
		if _, page := e.do("GET", path, nil, nil); !strings.Contains(page, `data-level-bar="left"`) {
			t.Errorf("%s has no sound meter", path)
		}
	}
}

func TestNoSoundLevel(t *testing.T) {
	e := newEnv(t)
	e.setupAndLogin()
	if resp, _ := e.do("GET", "/api/audio/level", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("level without a meter: %d", resp.StatusCode)
	}
	if _, page := e.do("GET", "/", nil, nil); strings.Contains(page, "data-level") {
		t.Error("meter shown without one")
	}
}
