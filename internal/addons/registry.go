package addons

import (
	"context"

	"github.com/elliotmatson/roomnode/internal/config"
)

// Adopter is implemented by add-ons that can take over an existing unit.
type Adopter interface{ Adopt(ctx context.Context) }

// All returns every add-on section, in dashboard order. Call AdoptAll before
// loading stored settings so pre-existing units (satellite.service,
// beszel-agent.service) are reported as enabled and left untouched.
func All(env Env) []config.Section {
	return []config.Section{
		NewCompanion(env),
		NewSatellite(env),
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
