package server

// Login throttling and the client address behind a proxy.
//
// Wrong passwords earn a growing delay instead of a hard lockout: after a
// few free attempts each further failure doubles the wait before the next
// try from that address (up to a minute). Nobody is ever locked out for
// long, so an attacker can't keep the real admin out, but guessing is slowed
// to a crawl. A second, fleet-wide counter adds a short delay for everyone
// once failures pile up from many addresses (a spray through a proxy that
// we don't trust, or rotating spoofed addresses).
//
// The address is the TCP peer, or the right-most untrusted entry of
// X-Forwarded-For when the peer is a trusted proxy (ROOMNODE_TRUSTED_PROXIES;
// by default loopback and private networks, which covers a proxy such as
// tsdproxy on the same Docker host).

import (
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

type throttleEntry struct {
	fails int
	last  time.Time
}

type throttle struct {
	now      func() time.Time
	window   time.Duration // failures older than this are forgotten
	free     int           // failures before delays start
	base     time.Duration // first delay
	maxDelay time.Duration

	mu   sync.Mutex
	keys map[string]*throttleEntry
}

func newThrottle(now func() time.Time, free int, base, maxDelay time.Duration) *throttle {
	return &throttle{now: now, window: 15 * time.Minute, free: free, base: base, maxDelay: maxDelay, keys: map[string]*throttleEntry{}}
}

func (t *throttle) delay(fails int) time.Duration {
	if fails <= t.free {
		return 0
	}
	d := t.base
	for i := t.free + 1; i < fails && d < t.maxDelay; i++ {
		d *= 2
	}
	return min(d, t.maxDelay)
}

func (t *throttle) entry(key string) *throttleEntry {
	e := t.keys[key]
	if e != nil && t.now().Sub(e.last) > t.window {
		delete(t.keys, key)
		return nil
	}
	return e
}

// wait reports how long key must wait before its next attempt (0 = now).
func (t *throttle) wait(key string) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.waitLocked(key)
}

func (t *throttle) waitLocked(key string) time.Duration {
	e := t.entry(key)
	if e == nil {
		return 0
	}
	return max(0, e.last.Add(t.delay(e.fails)).Sub(t.now()))
}

// fail records a failed attempt.
func (t *throttle) fail(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.failLocked(key)
}

func (t *throttle) failLocked(key string) {
	e := t.entry(key)
	if e == nil {
		if len(t.keys) >= 10_000 { // bound memory under a spray of addresses
			for k := range t.keys {
				t.entry(k)
			}
		}
		e = &throttleEntry{}
		t.keys[key] = e
	}
	e.fails++
	e.last = t.now()
}

// reset forgets a key's failures after a successful login.
func (t *throttle) reset(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.keys, key)
}

// forgive takes back one failure, for an attempt that succeeded after all.
func (t *throttle) forgive(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e := t.entry(key); e != nil && e.fails > 0 {
		e.fails--
	}
}

// loginGuard combines the per-address and fleet-wide throttles.
type loginGuard struct {
	perIP, global *throttle
}

const globalKey = "*"

func newLoginGuard(now func() time.Time) *loginGuard {
	return &loginGuard{
		perIP:  newThrottle(now, 3, time.Second, time.Minute),
		global: newThrottle(now, 50, time.Second, 10*time.Second),
	}
}

// wait is how long ip must wait before trying again.
func (g *loginGuard) wait(ip string) time.Duration {
	return max(g.perIP.wait(ip), g.global.wait(globalKey))
}

func (g *loginGuard) fail(ip string) {
	g.perIP.fail(ip)
	g.global.fail(globalKey)
}

// begin starts a login attempt from ip: it returns the wait when ip must
// hold off, else 0 with the attempt already counted as a failure. Counting
// before the password is checked means requests racing in together can't
// all see a zero wait; a right password then takes it back with ok.
func (g *loginGuard) begin(ip string) time.Duration {
	g.perIP.mu.Lock() // both held, so the check and the count are one step
	defer g.perIP.mu.Unlock()
	g.global.mu.Lock()
	defer g.global.mu.Unlock()
	if d := max(g.perIP.waitLocked(ip), g.global.waitLocked(globalKey)); d > 0 {
		return d
	}
	g.perIP.failLocked(ip)
	g.global.failLocked(globalKey)
	return 0
}

// ok ends an attempt from begin that had the right password.
func (g *loginGuard) ok(ip string) {
	g.perIP.reset(ip)
	g.global.forgive(globalKey)
}

func (g *loginGuard) reset(ip string) { g.perIP.reset(ip) }

// waitText says how long to wait, for people.
func waitText(d time.Duration) string {
	s := int(d.Round(time.Second) / time.Second)
	if s <= 1 {
		return "a second"
	}
	return strconv.Itoa(s) + " seconds"
}

// defaultTrustedProxies are the peers whose X-Forwarded-For is believed when
// ROOMNODE_TRUSTED_PROXIES is unset: loopback and private networks (Docker
// bridges included). Tailscale's 100.64.0.0/10 is deliberately not here:
// those are tailnet clients, not proxies.
var defaultTrustedProxies = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("fc00::/7"),
}

// ParseTrustedProxies parses ROOMNODE_TRUSTED_PROXIES: a list of CIDRs or
// addresses, or "none" to trust nobody. An empty string means the defaults
// (nil).
func ParseTrustedProxies(s string) ([]netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	out := []netip.Prefix{}
	if strings.EqualFold(s, "none") {
		return out, nil
	}
	for _, f := range splitList(s) {
		if p, err := netip.ParsePrefix(f); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(f)
		if err != nil {
			return nil, err
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, nil
}

func (s *Server) trustedProxy(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range s.trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// clientIP is the address to throttle and log: the TCP peer, or, when the
// peer is a trusted proxy, the right-most X-Forwarded-For entry that isn't
// itself a trusted proxy.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !s.trustedProxy(peer) {
		return host
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break // garbage: stop at the last address we could read
		}
		if !s.trustedProxy(a) {
			return a.Unmap().String()
		}
		host = a.Unmap().String()
	}
	return host
}
