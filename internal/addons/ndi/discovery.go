package ndi

import (
	"context"
	"log/slog"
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
// A source stays listed until it has been missing for TTL, so a single lost
// mDNS reply doesn't make it flicker out of Companion's dropdown.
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
	seen    map[string]time.Time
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
	for _, n := range names {
		if n = cleanName(n); n != "" {
			d.seen[n] = now
		}
	}
	for n, t := range d.seen {
		if now.Sub(t) > d.TTL {
			delete(d.seen, n)
		}
	}
	list := Merge(d.Static, keys(d.seen))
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
