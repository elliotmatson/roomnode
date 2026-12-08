// Package store persists every config.Section of a device in one JSON
// document, keyed by Section.Name():
//
//	{ "auth": {...}, "display": {...}, "satellite": {...} }
//
// The file lives on the writable data partition (default
// /var/lib/roomnode/config.json) because the root filesystem is read-only.
// Writes are atomic (temp file + fsync + rename). Keys in the file that no
// registered section claims are preserved, so a newer or older agent never
// drops another version's settings.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/elliotmatson/roomnode/internal/config"
)

// DefaultPath is where the device config lives on a real roomnode.
const DefaultPath = "/var/lib/roomnode/config.json"

// Persister is an optional interface for sections whose stored form differs
// from what Get returns: e.g. auth hides the password hash from Get (which
// the dashboard and API show) but must still persist it. If a section
// implements Persister, the store writes Persist() to disk instead of Get(),
// and on load passes that stored form back to Set.
type Persister interface {
	Persist() any
}

// DocValidator is an optional interface for sections whose settings depend
// on other sections' (e.g. Companion and Companion Satellite can't both be
// on). Set and Import call ValidateDoc on every registered section that
// implements it before applying anything: next returns a section's incoming
// value (nil if it isn't changing) and section looks a section up.
type DocValidator interface {
	ValidateDoc(next func(name string) json.RawMessage, section func(name string) (config.Section, bool)) error
}

// ErrUnknownSection is returned for names that were never registered.
var ErrUnknownSection = errors.New("unknown config section")

// Change is sent to subscribers after a section's settings changed.
type Change struct {
	Section string `json:"section"`
	Value   any    `json:"value"` // the section's Get() after the change
}

// Store holds the registered sections and the on-disk document.
type Store struct {
	// wmu serialises Set, Import and Load. It is held while sections apply
	// their settings, which can take a while (add-ons run systemctl); mu is
	// not, so Get, Sections and Export don't wait for an apply.
	wmu      sync.Mutex
	mu       sync.Mutex // guards the fields below
	path     string
	log      *slog.Logger
	sections map[string]config.Section
	order    []string
	// extra holds keys from the file that no registered section has
	// accepted: unknown sections, and sections whose stored value failed
	// to load. They are written back unchanged on every save.
	extra    map[string]json.RawMessage
	loadErrs map[string]error

	subMu sync.Mutex
	subs  []chan Change
}

// New returns a Store backed by path ("" means DefaultPath).
func New(path string, log *slog.Logger) *Store {
	if path == "" {
		path = DefaultPath
	}
	if log == nil {
		log = slog.Default()
	}
	return &Store{
		path:     path,
		log:      log,
		sections: map[string]config.Section{},
		extra:    map[string]json.RawMessage{},
		loadErrs: map[string]error{},
	}
}

// Path is the backing file.
func (s *Store) Path() string { return s.path }

// Register adds sections. Call before Load. Names must be unique.
func (s *Store) Register(secs ...config.Section) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sec := range secs {
		n := sec.Name()
		if n == "" {
			return errors.New("store: section with empty name")
		}
		if _, dup := s.sections[n]; dup {
			return fmt.Errorf("store: section %q registered twice", n)
		}
		s.sections[n] = sec
		s.order = append(s.order, n)
	}
	return nil
}

// Load reads the file and calls Set on every registered section that has a
// stored value. A missing file is not an error (first boot). A section whose
// stored value is rejected keeps its defaults; its stored value is kept in
// the file untouched and the error is reported by LoadErrors and returned
// (joined) so main can log it, but loading continues for other sections.
func (s *Store) Load() error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: read %s: %w", s.path, err)
	}
	doc := map[string]json.RawMessage{}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &doc); err != nil {
			return fmt.Errorf("store: parse %s: %w", s.path, err)
		}
	}
	var errs []error
	s.extra = map[string]json.RawMessage{}
	s.loadErrs = map[string]error{}
	for name, raw := range doc {
		sec, ok := s.sections[name]
		if !ok {
			s.extra[name] = raw
			continue
		}
		if err := sec.Set(raw); err != nil {
			s.extra[name] = raw
			s.loadErrs[name] = err
			errs = append(errs, fmt.Errorf("section %q: %w", name, err))
			s.log.Warn("config section rejected stored value; using defaults", "section", name, "err", err)
		}
	}
	return errors.Join(errs...)
}

// LoadErrors returns sections whose stored value failed to apply at Load.
func (s *Store) LoadErrors() map[string]error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]error, len(s.loadErrs))
	for k, v := range s.loadErrs {
		out[k] = v
	}
	return out
}

// Sections returns registered sections in registration order.
func (s *Store) Sections() []config.Section {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]config.Section, 0, len(s.order))
	for _, n := range s.order {
		out = append(out, s.sections[n])
	}
	return out
}

// Section looks up a registered section.
func (s *Store) Section(name string) (config.Section, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sec, ok := s.sections[name]
	return sec, ok
}

// Get returns a section's current settings (its Get()).
func (s *Store) Get(name string) (any, error) {
	sec, ok := s.Section(name)
	if !ok {
		return nil, ErrUnknownSection
	}
	return sec.Get(), nil
}

// Set validates and applies raw to one section via Section.Set, then
// persists the whole document atomically. If Set rejects the value nothing
// changes. If the write fails the section is rolled back to its previous
// value and the write error is returned.
func (s *Store) Set(name string, raw json.RawMessage) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	sec, ok := s.Section(name)
	if !ok {
		return ErrUnknownSection
	}
	if err := s.validateDoc(map[string]json.RawMessage{name: raw}); err != nil {
		return err
	}
	prev, perr := json.Marshal(stored(sec))
	if err := sec.Set(raw); err != nil {
		return err
	}
	s.mu.Lock()
	err := s.saveLocked()
	if err == nil {
		delete(s.extra, name)
		delete(s.loadErrs, name)
	}
	s.mu.Unlock()
	if err != nil {
		if perr == nil {
			if rerr := sec.Set(prev); rerr != nil {
				s.log.Error("config rollback failed", "section", name, "err", rerr)
			}
		}
		return err
	}
	s.notify(Change{Section: name, Value: sec.Get()})
	return nil
}

// validateDoc runs every DocValidator against an incoming change. It is
// called with wmu held, so the sections' current values can't move.
func (s *Store) validateDoc(doc map[string]json.RawMessage) error {
	var vs []DocValidator
	for _, sec := range s.Sections() {
		if v, ok := sec.(DocValidator); ok {
			vs = append(vs, v)
		}
	}
	next := func(n string) json.RawMessage { return doc[n] }
	for _, v := range vs {
		if err := v.ValidateDoc(next, s.Section); err != nil {
			return err
		}
	}
	return nil
}

// Export returns the whole document as it would be written to disk,
// including unknown keys. Persisted secrets (e.g. the auth password hash)
// ARE included when a section implements Persister; callers exposing this
// over the network should use ExportPublic.
func (s *Store) Export() map[string]json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, _ := s.docLocked(true)
	return doc
}

// ExportPublic is Export using each section's Get() (no persisted secrets).
func (s *Store) ExportPublic() map[string]json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, _ := s.docLocked(false)
	return doc
}

// Import applies a full or partial document (as pushed by the
// orchestrator). Every known section in doc is Set; if any rejects its
// value, the sections already applied are rolled back and nothing is
// written. Unknown keys are kept and persisted. Sections absent from doc are
// left as they are.
func (s *Store) Import(doc map[string]json.RawMessage) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if err := s.validateDoc(doc); err != nil {
		return err
	}
	names := make([]string, 0, len(doc))
	for n := range doc {
		names = append(names, n)
	}
	sort.Strings(names)
	type undo struct {
		sec  config.Section
		prev json.RawMessage
	}
	var applied []undo
	rollback := func() {
		for i := len(applied) - 1; i >= 0; i-- {
			if err := applied[i].sec.Set(applied[i].prev); err != nil {
				s.log.Error("config import rollback failed", "section", applied[i].sec.Name(), "err", err)
			}
		}
	}
	for _, n := range names {
		sec, ok := s.Section(n)
		if !ok {
			continue
		}
		prev, err := json.Marshal(stored(sec))
		if err != nil {
			rollback()
			return fmt.Errorf("section %q: snapshot: %w", n, err)
		}
		if err := sec.Set(doc[n]); err != nil {
			rollback()
			return fmt.Errorf("section %q: %w", n, err)
		}
		applied = append(applied, undo{sec, prev})
	}
	s.mu.Lock()
	oldExtra := s.extra
	s.extra = map[string]json.RawMessage{}
	for k, v := range oldExtra {
		s.extra[k] = v
	}
	for _, n := range names {
		if _, known := s.sections[n]; known {
			delete(s.extra, n)
			delete(s.loadErrs, n)
		} else {
			s.extra[n] = doc[n]
		}
	}
	if err := s.saveLocked(); err != nil {
		s.extra = oldExtra
		s.mu.Unlock()
		rollback()
		return err
	}
	s.mu.Unlock()
	for _, u := range applied {
		s.notify(Change{Section: u.sec.Name(), Value: u.sec.Get()})
	}
	return nil
}

// Subscribe returns a channel receiving every successful change, and a
// cancel func. Slow subscribers miss changes rather than block writers.
func (s *Store) Subscribe() (<-chan Change, func()) {
	ch := make(chan Change, 16)
	s.subMu.Lock()
	s.subs = append(s.subs, ch)
	s.subMu.Unlock()
	return ch, func() {
		s.subMu.Lock()
		defer s.subMu.Unlock()
		for i, c := range s.subs {
			if c == ch {
				s.subs = append(s.subs[:i], s.subs[i+1:]...)
				close(ch)
				return
			}
		}
	}
}

func (s *Store) notify(c Change) {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	for _, ch := range s.subs {
		select {
		case ch <- c:
		default:
		}
	}
}

func stored(sec config.Section) any {
	if p, ok := sec.(Persister); ok {
		return p.Persist()
	}
	return sec.Get()
}

func (s *Store) docLocked(persist bool) (map[string]json.RawMessage, error) {
	doc := make(map[string]json.RawMessage, len(s.extra)+len(s.sections))
	for k, v := range s.extra {
		doc[k] = v
	}
	for n, sec := range s.sections {
		if _, failed := s.loadErrs[n]; failed {
			continue // keep the stored (rejected) value rather than defaults
		}
		var v any
		if persist {
			v = stored(sec)
		} else {
			v = sec.Get()
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("section %q: %w", n, err)
		}
		doc[n] = b
	}
	return doc, nil
}

func (s *Store) saveLocked() error {
	doc, err := s.docLocked(true)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("store: encode: %w", err)
	}
	return writeAtomic(s.path, append(b, '\n'))
}

// writeAtomic writes data to path via a temp file in the same directory,
// fsyncs it, renames it over path and fsyncs the directory. Mode 0600: the
// document can hold a password hash and OIDC client secret.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("store: mkdir: %w", err)
	}
	f, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("store: temp file: %w", err)
	}
	tmp := f.Name()
	cleanup := func() { f.Close(); os.Remove(tmp) }
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("store: chmod: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("store: write: %w", err)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("store: sync: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("store: close: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("store: rename: %w", err)
	}
	if d, err := os.Open(dir); err == nil {
		d.Sync() // best effort; not supported everywhere
		d.Close()
	}
	return nil
}
