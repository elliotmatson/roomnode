package addons

import (
	"context"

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
	return []config.Section{
		companion,
		satellite,
		NewUSBIP(env),
		NewSer2net(env),
		NewNUT(env),
		NewTailscale(env),
		NewBeszel(env),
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
