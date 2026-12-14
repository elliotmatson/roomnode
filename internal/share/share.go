// Package share lets rooms copy presentations and settings from each
// other (docs/design/nearby.md). It pulls: room B lists the rooms it finds
// over mDNS, pairs with room A by a code A shows on its screen and its
// dashboard, and from then on may read A's presentations and shareable
// settings. A paired room can only read; it never changes another room.
package share

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Service is the mDNS service rooms announce (by avahi, from the image).
const Service = "_roomnode._tcp"

const (
	// PairFor is how long a pairing code works.
	PairFor    = 2 * time.Minute
	pairTries  = 5
	startEvery = 5 * time.Second // between codes, so a stranger can't keep the screen busy
	maxRooms   = 50
	tokenLen   = 24

	// Pairing needs no login, and a code takes over the screen, so codes
	// are capped: perIP from one address and allIPs from any, within
	// startWindow. With PairFor at 2 minutes, a stranger holds the screen
	// at most 6 minutes in 10 from one address and 20 in an hour from many.
	startWindow = 10 * time.Minute
	perIP       = 3
	allWindow   = time.Hour
	allIPs      = 10
)

var (
	ErrOff       = errors.New("this room doesn't share")
	ErrBusy      = errors.New("a code was asked for a moment ago; try again in a few seconds")
	ErrPairing   = errors.New("another room's code is showing; try again when it runs out")
	ErrTooMany   = errors.New("too many codes were asked for; try again later")
	ErrNoCode    = errors.New("no code is showing; ask for a new one")
	ErrWrongCode = errors.New("that code isn't right")
)

// Room names another room: who asked to pair, or one this room may copy from.
type Room struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// reader is a room that may copy from this one.
type reader struct {
	Room
	Hash    string    `json:"hash"`
	Created time.Time `json:"created"`
	Used    time.Time `json:"used,omitempty"`
}

// Source is a room this one may copy from.
type Source struct {
	Room
	Token string    `json:"token"`
	Addr  string    `json:"addr"` // host:port last seen
	Added time.Time `json:"added"`
}

type state struct {
	ID      string   `json:"id"`
	Off     bool     `json:"off,omitempty"`
	Readers []reader `json:"readers"`
	Sources []Source `json:"sources"`
}

// Store keeps this room's ID, the rooms paired either way, and the code
// while one is showing. The file holds tokens: it's written 0600.
type Store struct {
	path string
	now  func() time.Time

	mu        sync.Mutex
	st        state
	code      string
	codeEnd   time.Time
	codeFor   Room
	wrong     int
	lastStart time.Time
	starts    []start // codes shown within allWindow, oldest first
}

// start is a code shown, and the address that asked for it.
type start struct {
	at time.Time
	ip string
}

// New loads the store at path ("" keeps nothing), making the room's ID on
// first use.
func New(path string) *Store {
	s := &Store{path: path, now: time.Now}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			json.Unmarshal(b, &s.st)
		}
	}
	if s.st.ID == "" {
		s.st.ID = randomHex(8)
		s.saveLocked()
	}
	return s
}

// SetNow replaces the clock (tests).
func (s *Store) SetNow(now func() time.Time) { s.now = now }

// ID is this room's own ID.
func (s *Store) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.ID
}

// Shared reports whether nearby rooms may pair with this one.
func (s *Store) Shared() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.st.Off
}

// SetShared turns sharing on or off. Off cancels a code; rooms already
// paired keep their access until removed.
func (s *Store) SetShared(on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.Off = !on
	if !on {
		s.code = ""
	}
	return s.saveLocked()
}

// Start shows a code for room from, asked for from address ip. While a
// code is showing it isn't replaced: the same room gets the same code
// (and the same end) again, any other is refused with ErrPairing. Codes
// are capped per address and overall (ErrTooMany).
func (s *Store) Start(from Room, ip string) (string, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.st.Off {
		return "", time.Time{}, ErrOff
	}
	showing := s.code != "" && now.Before(s.codeEnd)
	if showing && from.ID != s.codeFor.ID {
		return "", time.Time{}, ErrPairing
	}
	if now.Sub(s.lastStart) < startEvery {
		return "", time.Time{}, ErrBusy
	}
	kept := s.starts[:0]
	mine := 0
	for _, st := range s.starts {
		if now.Sub(st.at) < allWindow {
			kept = append(kept, st)
			if st.ip == ip && now.Sub(st.at) < startWindow {
				mine++
			}
		}
	}
	s.starts = kept
	if mine >= perIP || len(s.starts) >= allIPs {
		return "", time.Time{}, ErrTooMany
	}
	s.lastStart = now
	s.starts = append(s.starts, start{at: now, ip: ip})
	if showing {
		return s.code, s.codeEnd, nil
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		panic(err)
	}
	s.code, s.codeEnd, s.codeFor, s.wrong = fmt.Sprintf("%06d", n.Int64()), now.Add(PairFor), from, 0
	return s.code, s.codeEnd, nil
}

// Pending returns the code while it's valid, and the room it's for.
func (s *Store) Pending() (code string, from Room, until time.Time, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.code == "" || !s.now().Before(s.codeEnd) {
		return "", Room{}, time.Time{}, false
	}
	return s.code, s.codeFor, s.codeEnd, true
}

// Cancel takes the code away.
func (s *Store) Cancel() {
	s.mu.Lock()
	s.code = ""
	s.mu.Unlock()
}

// Redeem trades the code for a token that lets room from read this one.
// Only the room the code was made for can use it; too many wrong codes
// cancel it.
func (s *Store) Redeem(from Room, code string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.st.Off || s.code == "" || !now.Before(s.codeEnd) {
		return "", ErrNoCode
	}
	if from.ID != s.codeFor.ID || subtle.ConstantTimeCompare([]byte(code), []byte(s.code)) != 1 {
		if s.wrong++; s.wrong >= pairTries {
			s.code = ""
		}
		return "", ErrWrongCode
	}
	s.code = ""
	tok := randomToken()
	out := s.st.Readers[:0]
	for _, r := range s.st.Readers {
		if r.ID != from.ID {
			out = append(out, r)
		}
	}
	s.st.Readers = out
	if len(s.st.Readers) >= maxRooms {
		s.st.Readers = s.st.Readers[1:]
	}
	s.st.Readers = append(s.st.Readers, reader{Room: from, Hash: hashToken(tok), Created: now})
	return tok, s.saveLocked()
}

// Reader returns the room a token belongs to.
func (s *Store) Reader(token string) (Room, bool) {
	if token == "" || len(token) > 128 {
		return Room{}, false
	}
	h := hashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.st.Readers {
		if subtle.ConstantTimeCompare([]byte(s.st.Readers[i].Hash), []byte(h)) == 1 {
			now := s.now()
			if now.Sub(s.st.Readers[i].Used) > time.Hour {
				s.st.Readers[i].Used = now
				s.saveLocked()
			}
			return s.st.Readers[i].Room, true
		}
	}
	return Room{}, false
}

// ReaderInfo is a room that may copy from this one, for the dashboard.
type ReaderInfo struct {
	Room
	Created, Used time.Time
}

// Readers lists the rooms that may copy from this one, by name.
func (s *Store) Readers() []ReaderInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ReaderInfo, 0, len(s.st.Readers))
	for _, r := range s.st.Readers {
		out = append(out, ReaderInfo{Room: r.Room, Created: r.Created, Used: r.Used})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// RemoveReader takes room id's access away.
func (s *Store) RemoveReader(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.st.Readers[:0]
	for _, r := range s.st.Readers {
		if r.ID != id {
			out = append(out, r)
		}
	}
	s.st.Readers = out
	return s.saveLocked()
}

// AddSource keeps the token for copying from src, at addr.
func (s *Store) AddSource(src Room, token, addr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.st.Sources[:0]
	for _, x := range s.st.Sources {
		if x.ID != src.ID {
			out = append(out, x)
		}
	}
	s.st.Sources = out
	if len(s.st.Sources) >= maxRooms {
		s.st.Sources = s.st.Sources[1:]
	}
	s.st.Sources = append(s.st.Sources, Source{Room: src, Token: token, Addr: addr, Added: s.now()})
	return s.saveLocked()
}

// Source returns the room this one may copy from by ID.
func (s *Store) Source(id string) (Source, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.st.Sources {
		if x.ID == id {
			return x, true
		}
	}
	return Source{}, false
}

// Sources lists the rooms this one may copy from.
func (s *Store) Sources() []Source {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Source(nil), s.st.Sources...)
}

// Seen notes where source id was last found, and its name.
func (s *Store) Seen(id, name, addr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.st.Sources {
		if x := &s.st.Sources[i]; x.ID == id && (x.Addr != addr || x.Name != name) {
			x.Addr, x.Name = addr, name
			s.saveLocked()
		}
	}
}

// RemoveSource forgets source id.
func (s *Store) RemoveSource(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.st.Sources[:0]
	for _, x := range s.st.Sources {
		if x.ID != id {
			out = append(out, x)
		}
	}
	s.st.Sources = out
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(s.st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func randomToken() string {
	b := make([]byte, tokenLen)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}
