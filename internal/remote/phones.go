package remote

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
	"sync"
	"time"
)

// Pairing a phone (docs/design/remote.md): staff press Pair a phone on the
// dashboard, the TV shows a six-digit code (and a QR code holding it) for
// PairFor, and a phone that sends the code gets a session until the end of
// the day in the room's time zone. Sessions are kept hashed in a file so a
// restart doesn't sign phones out.

const (
	PairFor       = 2 * time.Minute
	pairTries     = 5 // wrong codes before the code is cancelled
	maxPhones     = 50
	phoneTokenLen = 16
)

var (
	ErrNoCode    = errors.New("no code is showing; press Pair a phone again")
	ErrWrongCode = errors.New("that code isn't right")
)

type phoneSession struct {
	Hash    string    `json:"hash"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires"`
}

// Phones holds the pairing code and the phones' sessions.
type Phones struct {
	path string
	now  func() time.Time
	zone func() *time.Location

	mu       sync.Mutex
	code     string
	codeEnd  time.Time
	wrong    int
	sessions []phoneSession
}

// NewPhones loads the sessions kept at path ("" keeps none). zone is the
// room's time zone (nil: local).
func NewPhones(path string, zone func() *time.Location) *Phones {
	p := &Phones{path: path, now: time.Now, zone: zone}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			json.Unmarshal(b, &p.sessions)
		}
	}
	return p
}

// SetNow replaces the clock (tests).
func (p *Phones) SetNow(now func() time.Time) { p.now = now }

func (p *Phones) location() *time.Location {
	if p.zone != nil {
		if z := p.zone(); z != nil {
			return z
		}
	}
	return time.Local
}

// Start makes a new code, valid for PairFor, replacing any other.
func (p *Phones) Start() (code string, until time.Time) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		panic(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.code = fmt.Sprintf("%06d", n.Int64())
	p.codeEnd = p.now().Add(PairFor)
	p.wrong = 0
	return p.code, p.codeEnd
}

// Stop cancels the code.
func (p *Phones) Stop() {
	p.mu.Lock()
	p.code = ""
	p.mu.Unlock()
}

// Showing returns the code while it's valid.
func (p *Phones) Showing() (string, time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.code == "" || !p.now().Before(p.codeEnd) {
		return "", time.Time{}, false
	}
	return p.code, p.codeEnd, true
}

// Redeem trades the code for a session token, which ends at the end of
// the day. A right code is used up; too many wrong ones cancel it.
func (p *Phones) Redeem(code string) (token string, expires time.Time, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if p.code == "" || !now.Before(p.codeEnd) {
		return "", time.Time{}, ErrNoCode
	}
	if subtle.ConstantTimeCompare([]byte(code), []byte(p.code)) != 1 {
		p.wrong++
		if p.wrong >= pairTries {
			p.code = ""
		}
		return "", time.Time{}, ErrWrongCode
	}
	p.code = ""
	b := make([]byte, phoneTokenLen)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	expires = endOfDay(now, p.location())
	p.pruneLocked(now)
	if len(p.sessions) >= maxPhones {
		p.sessions = p.sessions[1:]
	}
	p.sessions = append(p.sessions, phoneSession{Hash: hashToken(token), Created: now, Expires: expires})
	p.saveLocked()
	return token, expires, nil
}

// Check returns when a phone's session ends, or false.
func (p *Phones) Check(token string) (time.Time, bool) {
	if token == "" || len(token) > 64 {
		return time.Time{}, false
	}
	h := hashToken(token)
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for _, s := range p.sessions {
		if subtle.ConstantTimeCompare([]byte(s.Hash), []byte(h)) == 1 && now.Before(s.Expires) {
			return s.Expires, true
		}
	}
	return time.Time{}, false
}

// Count is how many phones are signed in.
func (p *Phones) Count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pruneLocked(p.now())
	return len(p.sessions)
}

// SignOutAll ends every phone's session.
func (p *Phones) SignOutAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sessions = nil
	p.saveLocked()
}

func (p *Phones) pruneLocked(now time.Time) {
	out := p.sessions[:0]
	for _, s := range p.sessions {
		if now.Before(s.Expires) {
			out = append(out, s)
		}
	}
	p.sessions = out
}

func (p *Phones) saveLocked() {
	if p.path == "" {
		return
	}
	b, _ := json.Marshal(p.sessions)
	tmp := p.path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(p.path), 0o755); err != nil {
		return
	}
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, p.path)
	}
}

func hashToken(t string) string {
	s := sha256.Sum256([]byte(t))
	return hex.EncodeToString(s[:])
}

func endOfDay(now time.Time, zone *time.Location) time.Time {
	t := now.In(zone)
	return time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, zone)
}
