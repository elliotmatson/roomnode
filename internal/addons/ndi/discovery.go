package ndi

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"slices"
	"sort"
	"sync"
	"time"
)

// Browser performs one browse for NDI senders and returns the instance names
// seen (e.g. "STUDIO-PC (Camera 1)").
type Browser interface {
	Browse(ctx context.Context) ([]string, error)
}

// AddrBrowser is a Browser that can also say where each sender is.
type AddrBrowser interface {
	BrowseAddrs(ctx context.Context) (map[string]string, error)
}

// Discovery periodically browses for NDI sources and reports the merged list.
//
// A source counts as online until it has been missing for TTL, so a single
// lost mDNS reply doesn't make it flicker out of Companion's dropdown.
// Without Remember it is then dropped from the list. With Remember (as a
// BirdDog does) every source seen stays listed, offline, until Forget, and
// the list is kept in a file across restarts.
type Discovery struct {
	b        Browser
	onChange func([]string)
	log      *slog.Logger

	// Interval between browses; TTL before an unseen source is dropped.
	Interval, TTL time.Duration
	// Static names are always listed (e.g. sources on other subnets).
	Static []string
	now    func() time.Time

	mu      sync.Mutex
	seen    map[string]time.Time // online sources: when last seen
	known   map[string]Known     // remembered sources (Remember)
	path    string               // where known is kept; "" without Remember
	savedAt time.Time
	addrs   map[string]string
	last    []string
	started bool
	kick    chan struct{}
}

// NewDiscovery returns a Discovery that calls onChange with the full sorted
// list whenever it changes (and once after the first browse).
func NewDiscovery(b Browser, onChange func([]string), log *slog.Logger) *Discovery {
	if log == nil {
		log = slog.Default()
	}
	return &Discovery{
		b: b, onChange: onChange, log: log,
		Interval: 30 * time.Second, TTL: 2 * time.Minute,
		now: time.Now, seen: map[string]time.Time{}, addrs: map[string]string{}, kick: make(chan struct{}, 1),
	}
}

// Known is a remembered source.
type Known struct {
	Addr string    `json:"addr,omitempty"`
	Seen time.Time `json:"seen"`
}

// Source is one listed source, for the dashboard.
type Source struct {
	Name   string
	Addr   string
	Online bool
	Seen   time.Time // last seen; zero for a static name never seen
}

// MaxKnown bounds the remembered sources (anyone on the network can
// announce one); the longest unseen go first.
const MaxKnown = 256

// Remember keeps every source seen, in the file at path, until Forget.
// Call it before Run. A missing or unreadable file starts an empty list.
func (d *Discovery) Remember(path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.path = path
	d.known = map[string]Known{}
	if b, err := os.ReadFile(path); err == nil {
		var k map[string]Known
		if json.Unmarshal(b, &k) == nil {
			for n, v := range k {
				if n = cleanName(n); n != "" {
					d.known[n] = v
					if v.Addr != "" {
						d.addrs[n] = v.Addr
					}
				}
			}
		}
	}
	d.trimLocked()
	d.last = d.listLocked()
}

// Forget drops a remembered source, or with name "" every offline one. A
// source that is online comes back at the next browse.
func (d *Discovery) Forget(name string) {
	d.mu.Lock()
	if d.known == nil {
		d.mu.Unlock()
		return
	}
	now := d.now()
	for n := range d.known {
		if (name == "" && !d.onlineLocked(n, now)) || n == name {
			delete(d.known, n)
			delete(d.addrs, n)
		}
	}
	d.saveLocked(now)
	list := d.listLocked()
	changed := !slices.Equal(list, d.last)
	d.last = list
	d.mu.Unlock()
	if changed && d.onChange != nil {
		d.onChange(slices.Clone(list))
	}
}

// List returns the listed sources with whether each is online.
func (d *Discovery) List() []Source {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	out := make([]Source, 0, len(d.last))
	for _, n := range d.last {
		s := Source{Name: n, Addr: d.addrs[n], Online: d.onlineLocked(n, now), Seen: d.known[n].Seen}
		if t, ok := d.seen[n]; ok {
			s.Seen = t
		}
		out = append(out, s)
	}
	return out
}

func (d *Discovery) onlineLocked(n string, now time.Time) bool {
	t, ok := d.seen[n]
	return ok && now.Sub(t) <= d.TTL
}

func (d *Discovery) listLocked() []string {
	return Merge(d.Static, keys(d.seen), keys(d.known))
}

// trimLocked drops the longest-unseen remembered sources past MaxKnown.
func (d *Discovery) trimLocked() {
	if len(d.known) <= MaxKnown {
		return
	}
	names := keys(d.known)
	sort.Slice(names, func(i, j int) bool { return d.known[names[i]].Seen.After(d.known[names[j]].Seen) })
	for _, n := range names[MaxKnown:] {
		delete(d.known, n)
	}
}

// saveLocked writes the remembered list (atomically). Errors are logged:
// the list still works in memory.
func (d *Discovery) saveLocked(now time.Time) {
	if d.path == "" {
		return
	}
	b, _ := json.Marshal(d.known)
	tmp := d.path + ".tmp"
	err := os.WriteFile(tmp, b, 0o644)
	if err == nil {
		err = os.Rename(tmp, d.path)
	}
	if err != nil {
		d.log.Warn("couldn't save the NDI source list", "err", err)
		return
	}
	d.savedAt = now
}

// Run browses until ctx is done.
func (d *Discovery) Run(ctx context.Context) {
	t := time.NewTicker(d.Interval)
	defer t.Stop()
	for {
		d.Poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-d.kick:
		}
	}
}

// Refresh asks Run to browse now. It never blocks, so it is safe as the
// BirdDog Hooks.Refresh callback.
func (d *Discovery) Refresh() {
	select {
	case d.kick <- struct{}{}:
	default: // a refresh is already pending
	}
}

// Sources returns the current merged list.
func (d *Discovery) Sources() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.last)
}

// Addrs returns the last known address ("ip:port") of each listed source.
func (d *Discovery) Addrs() map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string]string{}
	for _, n := range d.last {
		if a := d.addrs[n]; a != "" {
			out[n] = a
		}
	}
	return out
}

// Poll runs one browse and merges the result. A browse error keeps the
// previous list (entries still age out by TTL).
func (d *Discovery) Poll(ctx context.Context) {
	var names []string
	var addrs map[string]string
	var err error
	if ab, ok := d.b.(AddrBrowser); ok {
		addrs, err = ab.BrowseAddrs(ctx)
		for n := range addrs {
			names = append(names, n)
		}
	} else {
		names, err = d.b.Browse(ctx)
	}
	if err != nil {
		d.log.Warn("ndi discovery browse failed", "err", err)
	}
	d.mu.Lock()
	for n, a := range addrs {
		if n = cleanName(n); n != "" && a != "" {
			d.addrs[n] = a
		}
	}
	list, changed := d.mergeLocked(names, d.now())
	first := !d.started
	d.started = true
	d.mu.Unlock()
	if (changed || first) && d.onChange != nil {
		d.onChange(list)
	}
}

func (d *Discovery) mergeLocked(names []string, now time.Time) ([]string, bool) {
	dirty := false
	for _, n := range names {
		if n = cleanName(n); n != "" {
			d.seen[n] = now
			if d.known != nil {
				k, had := d.known[n]
				if !had || k.Addr != d.addrs[n] {
					dirty = true
				}
				d.known[n] = Known{Addr: d.addrs[n], Seen: now}
			}
		}
	}
	for n, t := range d.seen {
		if now.Sub(t) > d.TTL {
			delete(d.seen, n)
		}
	}
	if d.known != nil {
		d.trimLocked()
		// New names right away; last-seen times at most hourly, to spare
		// the disk.
		if dirty || now.Sub(d.savedAt) > time.Hour {
			d.saveLocked(now)
		}
	}
	list := d.listLocked()
	changed := !slices.Equal(list, d.last)
	d.last = list
	return slices.Clone(list), changed
}

// Merge combines name lists, trimming, dropping empties and duplicates, and
// sorting the result.
func Merge(lists ...[]string) []string {
	set := map[string]bool{}
	for _, l := range lists {
		for _, n := range l {
			if n = cleanName(n); n != "" {
				set[n] = true
			}
		}
	}
	out := keys(set)
	if out == nil {
		out = []string{}
	}
	return out
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
