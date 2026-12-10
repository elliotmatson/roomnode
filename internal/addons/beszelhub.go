package addons

import (
	"context"

	"github.com/elliotmatson/roomnode/internal/config"
)

// BeszelHubSettings configures the Beszel hub. The hub keeps its own
// settings, users and systems in its data directory; roomnode only turns
// it on and off.
type BeszelHubSettings struct {
	Base
}

// BeszelHubUnit runs the Beszel hub baked into the image by image/build.sh
// (same pinned release as the agent).
const BeszelHubUnit = "beszel-hub.service"

// BeszelHubPort is where the hub's web page listens (the unit's --http).
const BeszelHubPort = 8090

// NewBeszelHub returns the "beszelhub" section.
func NewBeszelHub(env Env) *Addon[BeszelHubSettings] {
	return New(Spec[BeszelHubSettings]{
		Name: "beszelhub", Title: "Beszel hub", Summary: "Collects and shows stats from Beszel agents on other devices.", Unit: BeszelHubUnit,
		Fields: []config.Field{
			{Key: "enabled", Label: "Run the Beszel hub", Type: "bool",
				Help: "One device per site is enough. Create the first user on its page, then add each room with its agent's address."},
		},
		Extra: func(_ context.Context, _ Env, s BeszelHubSettings) any {
			if !s.Enabled {
				return nil
			}
			return webPage{Label: "Open Beszel", Port: BeszelHubPort}
		},
	}, env)
}
