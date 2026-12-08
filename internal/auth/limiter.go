package auth

import (
	"context"
	"net"
	"sync"
	"time"
)

func withSession(ctx context.Context, s *Session) context.Context {
	return context.WithValue(ctx, ctxKey{}, s)
}

// Limiter blocks a key (client address) after max attempts within window.
// The block lifts as old attempts age out of the window.
//
// Take counts an attempt before the password is checked, so parallel
// guesses can't all slip past a check-then-record gap, and a blocked
// client costs no password hashing. A successful attempt calls Reset.
type Limiter struct {
	max    int
	window time.Duration
	now    func() time.Time

	mu    sync.Mutex
	fails map[string][]time.Time
}

// NewLimiter returns a Limiter.
func NewLimiter(max int, window time.Duration) *Limiter {
	return &Limiter{max: max, window: window, now: time.Now, fails: map[string][]time.Time{}}
}

// Take records an attempt for key and reports whether it may go ahead.
// A refused attempt is not recorded.
func (l *Limiter) Take(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.prune(key)
	if len(f) >= l.max {
		return false
	}
	l.fails[key] = append(f, l.now())
	l.bound()
	return true
}

// Allow reports whether key may attempt a login now, without recording
// anything. Prefer Take.
func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.prune(key)) < l.max
}

// Fail records a failed attempt (for callers using Allow).
func (l *Limiter) Fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails[key] = append(l.prune(key), l.now())
	l.bound()
}

// Reset clears attempts after a successful login.
func (l *Limiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fails, key)
}

// bound keeps memory bounded under a spray of addresses. Caller holds mu.
func (l *Limiter) bound() {
	if len(l.fails) <= 10_000 {
		return
	}
	for k := range l.fails {
		if len(l.prune(k)) == 0 {
			delete(l.fails, k)
		}
	}
}

func (l *Limiter) prune(key string) []time.Time {
	cut := l.now().Add(-l.window)
	f := l.fails[key]
	i := 0
	for i < len(f) && !f[i].After(cut) {
		i++
	}
	f = f[i:]
	if len(f) == 0 {
		delete(l.fails, key)
		return nil
	}
	l.fails[key] = f
	return f
}

// LimitKey is the rate-limit key for a client address: the address for
// IPv4, its /64 network for IPv6 (one host usually has a whole /64, so
// per-address limits would be easy to dodge).
func LimitKey(ip string) string {
	p := net.ParseIP(ip)
	if p == nil {
		return ip
	}
	if v4 := p.To4(); v4 != nil {
		return v4.String()
	}
	return (&net.IPNet{IP: p.Mask(net.CIDRMask(64, 128)), Mask: net.CIDRMask(64, 128)}).String()
}
