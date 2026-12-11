package remote

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/elliotmatson/roomnode/internal/config"
)

// Settings is the "remote" config section: whether people may control the
// room from a phone (paired on the room, or with remote links from the
// orchestrator). Off by default; the orchestrator can turn it on for every room,
// a profile or one room.
type Settings struct {
	mu      sync.Mutex
	Enabled bool `json:"enabled"`
}

func (s *Settings) Name() string  { return "remote" }
func (s *Settings) Title() string { return "Phone remote" }

type settingsJSON struct {
	Enabled bool `json:"enabled"`
}

func (s *Settings) Get() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return settingsJSON{Enabled: s.Enabled}
}

func (s *Settings) Set(raw json.RawMessage) error {
	var v settingsJSON
	if len(raw) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&v); err != nil {
			return fmt.Errorf("remote: %w", err)
		}
	}
	s.mu.Lock()
	s.Enabled = v.Enabled
	s.mu.Unlock()
	return nil
}

func (s *Settings) Status() any { return nil }

func (s *Settings) Fields() []config.Field {
	return []config.Field{{Key: "enabled", Label: "Phone remote", Type: "bool",
		Help: "Lets phones control this screen: paired here, or with links from the orchestrator."}}
}

// On says whether the phone remote is allowed.
func (s *Settings) On() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Enabled
}

// ErrRemoteOff: a phone (a remote link) tried to control a room whose
// Phone remote setting is off.
var ErrRemoteOff = errors.New("the phone remote is off in this room")

// FromPhone says whether an action came from a phone: a remote link
// ("link: Sam") or a paired phone ("phone").
func FromPhone(by string) bool {
	return strings.HasPrefix(by, "link:") || by == "link" || strings.HasPrefix(by, "phone")
}
