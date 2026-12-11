package addons

import (
	"context"
	"log/slog"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
)

// Adopter is implemented by add-ons that can take over an existing unit.
type Adopter interface{ Adopt(ctx context.Context) }

// All returns every add-on section, in dashboard order. Call AdoptAll before
// loading stored settings so a pre-existing unit
// (beszel-agent.service) is reported as enabled and left untouched.
func All(env Env) []config.Section {
	// One installer for every add-on, so a download in flight is shared.
	env = env.withDefaults()
	companion, satellite := NewCompanion(env), NewSatellite(env)
	peer := func(name string) (string, bool) {
		switch name {
		case "companion":
			return companion.EnabledIn(nil)
		case "satellite":
			return satellite.EnabledIn(nil)
		}
		return "", false
	}
	companion.SetPeers(peer)
	satellite.SetPeers(peer)
	tsEnv := env
	tsEnv.companionPort = func() int { return companion.Settings().AdminPort }
	return []config.Section{
		companion,
		satellite,
		NewUSBIP(env),
		NewSer2net(env),
		NewNUT(env),
		NewTailscale(tsEnv),
		NewBeszel(env),
		NewBeszelHub(env),
		NewUptimeKuma(env),
		NewAES67(env),
	}
}

// AdoptAll calls Adopt on every section that supports it. It only reads
// unit state; it never changes the system.
func AdoptAll(ctx context.Context, sections []config.Section) {
	for _, s := range sections {
		if a, ok := s.(Adopter); ok {
			a.Adopt(ctx)
		}
	}
}

// AutoUpdater is implemented by add-ons that can follow a Bitfocus channel.
type AutoUpdater interface {
	AutoUpdate(ctx context.Context) error
}

// Automatic add-on updates run in this window, local time (hours).
const autoUpdateFrom, autoUpdateTo = 2, 5

// RunAutoUpdates installs newer Bitfocus builds for the add-ons whose
// settings ask for them, checking every half hour between 2 and 5 a.m. in
// zone ("" is local time), so a restart of Companion doesn't land during
// the day. It returns when ctx is done.
func RunAutoUpdates(ctx context.Context, sections []config.Section, zone func() string, log *slog.Logger) {
	t := time.NewTicker(30 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if !inAutoUpdateWindow(now, zone) {
				continue
			}
			for _, s := range sections {
				if u, ok := s.(AutoUpdater); ok {
					if err := u.AutoUpdate(ctx); err != nil && log != nil {
						log.Warn("add-on automatic update", "addon", s.Name(), "err", err)
					}
				}
			}
		}
	}
}

func inAutoUpdateWindow(now time.Time, zone func() string) bool {
	if zone != nil {
		if loc, err := time.LoadLocation(zone()); err == nil {
			now = now.In(loc)
		}
	}
	h := now.Hour()
	return h >= autoUpdateFrom && h < autoUpdateTo
}
