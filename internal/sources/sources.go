// Package sources tracks what a roomnode can show and what it is showing now.
package sources

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Kind is the type of a source.
type Kind string

const (
	KindNDI     Kind = "ndi"
	KindAirPlay Kind = "airplay"
	KindWeb     Kind = "web"
	// KindSlides was the Slides source, now the room's own presentations
	// (Presentation). Rules may still name it.
	KindSlides Kind = "slides"
	KindIdle   Kind = "idle"
	// KindPresentation plays a presentation (the orchestrator's or the
	// room's own): its slides show in other players (web, NDI) or its own
	// page.
	KindPresentation Kind = "presentation"
)

// Presentation is the source that plays presentations. It is listed only
// while the room has one (SetPresentation).
var Presentation = Source{Name: "Presentation", Kind: KindPresentation}

// Canonical returns the source's current name for one that was renamed:
// "Slides" (the old picture slideshow) is now "Presentation". Companion
// buttons, rules and saved choices may still use the old name.
func Canonical(name string) string {
	if strings.EqualFold(name, "Slides") {
		return Presentation.Name
	}
	return name
}

// Source is one thing the display can show.
type Source struct {
	Name string `json:"name"` // unique, shown in Companion's source list
	Kind Kind   `json:"kind"`
	// Target is kind-specific: an NDI source name, a URL, a playlist ID.
	Target string `json:"target,omitempty"`
}

// Status describes what is on screen.
type Status struct {
	Current    string // source name
	Connected  bool   // source is delivering video
	Resolution string // e.g. "1920x1080"
	FrameRate  string // e.g. "30"
}

// Switcher changes what the screen shows. The real one drives sway;
// tests use a fake.
type Switcher interface {
	Show(Source) error
	Restart() error
}

// ErrUnknownSource is returned when a name isn't in the registry.
var ErrUnknownSource = errors.New("unknown source")

// Manager holds the source list and the current selection.
type Manager struct {
	selMu     sync.Mutex   // serialises Select; held while the screen switches
	mu        sync.RWMutex // guards the fields below; never held across Show
	sw        Switcher
	sources   map[string]Source
	status    Status
	listeners []chan Status
	savePath  string // where the chosen source is kept across restarts
}

// TestPatternTarget marks the built-in test pattern, a page the display
// serves itself (shown by the web player).
const TestPatternTarget = "roomnode:test-pattern"

// TestPattern is the built-in test pattern source: colour bars, a grid,
// the screen resolution and a moving dot, for checking a screen.
var TestPattern = Source{Name: "Test pattern", Kind: KindWeb, Target: TestPatternTarget}

// NewManager returns a Manager with the built-in local sources.
func NewManager(sw Switcher) *Manager {
	m := &Manager{sw: sw, sources: map[string]Source{}}
	for _, s := range []Source{
		{Name: "Idle", Kind: KindIdle},
		{Name: "AirPlay", Kind: KindAirPlay},
		{Name: "Web", Kind: KindWeb},
		TestPattern,
	} {
		m.sources[s.Name] = s
	}
	m.status.Current = "Idle"
	return m
}

// Limits on discovered NDI sources: anyone on the network can announce
// them, so their number and names are bounded.
const (
	MaxNDISources = 256
	MaxNameLen    = 200
)

// ValidNDIName reports whether a discovered NDI name is usable: not
// empty, not too long, no control characters, and not starting with "-"
// (it is passed to the NDI viewer as a command-line argument).
func ValidNDIName(n string) bool {
	if n == "" || len(n) > MaxNameLen || strings.HasPrefix(n, "-") || !utf8.ValidString(n) {
		return false
	}
	for _, r := range n {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// SetNDISources replaces the discovered NDI sources, keeping local ones.
// Unusable names are skipped and at most MaxNDISources are kept.
func (m *Manager) SetNDISources(names []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for n, s := range m.sources {
		if s.Kind == KindNDI {
			delete(m.sources, n)
		}
	}
	added := 0
	for _, n := range names {
		if added >= MaxNDISources {
			break
		}
		if !ValidNDIName(n) {
			continue
		}
		if _, taken := m.sources[n]; !taken {
			m.sources[n] = Source{Name: n, Kind: KindNDI, Target: n}
			added++
		}
	}
}

// SetPresentation lists or removes the Presentation source.
func (m *Manager) SetPresentation(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if on {
		m.sources[Presentation.Name] = Presentation
	} else {
		delete(m.sources, Presentation.Name)
	}
}

// List returns all sources sorted by name.
func (m *Manager) List() []Source {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Source, 0, len(m.sources))
	for _, s := range m.sources {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Status returns what's on screen.
func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.status
}

// Select switches the display to the named source.
// Switching can take seconds (a player starting); readers such as Status
// and List don't wait for it.
func (m *Manager) Select(name string) error {
	m.selMu.Lock()
	defer m.selMu.Unlock()
	name = Canonical(name)
	m.mu.RLock()
	src, ok := m.sources[name]
	m.mu.RUnlock()
	if !ok {
		return ErrUnknownSource
	}
	if err := m.sw.Show(src); err != nil {
		return err
	}
	m.mu.Lock()
	m.status = Status{Current: name}
	st, path := m.status, m.savePath
	m.mu.Unlock()
	m.notify(st)
	if path != "" {
		saveName(path, name)
	}
	return nil
}

// Remember keeps the chosen source in path, so a restart (or a power cut)
// comes back to it. It returns the source chosen before the restart, or "".
func (m *Manager) Remember(path string) string {
	m.mu.Lock()
	m.savePath = path
	m.mu.Unlock()
	b, err := os.ReadFile(path)
	if err != nil || len(b) > MaxNameLen {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// saveName writes name to path atomically; failures only cost the restore.
func saveName(path, name string) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".source-*")
	if err != nil {
		return
	}
	_, err = tmp.WriteString(name + "\n")
	if cerr := tmp.Close(); err == nil && cerr == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
}

// Restart restarts the display stack.
func (m *Manager) Restart() error { return m.sw.Restart() }

// UpdateStatus records live details from the active player.
func (m *Manager) UpdateStatus(connected bool, res, fps string) {
	m.mu.Lock()
	m.status.Connected, m.status.Resolution, m.status.FrameRate = connected, res, fps
	st := m.status
	m.mu.Unlock()
	m.notify(st)
}

// Subscribe returns a channel that receives every status change.
func (m *Manager) Subscribe() (<-chan Status, func()) {
	ch := make(chan Status, 8)
	m.mu.Lock()
	m.listeners = append(m.listeners, ch)
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		for i, l := range m.listeners {
			if l == ch {
				m.listeners = append(m.listeners[:i], m.listeners[i+1:]...)
				close(ch)
				return
			}
		}
	}
}

func (m *Manager) notify(st Status) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, l := range m.listeners {
		select {
		case l <- st:
		default: // slow listener: drop rather than block the display
		}
	}
}
