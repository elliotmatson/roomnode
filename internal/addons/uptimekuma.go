package addons

import (
	"context"

	"github.com/elliotmatson/roomnode/internal/config"
)

// UptimeKumaSettings configures Uptime Kuma. Kuma keeps its own monitors,
// users and settings in its container volume; roomnode only turns it on
// and off.
type UptimeKumaSettings struct {
	Base
}

// UptimeKumaUnit runs Uptime Kuma in Podman, from an image pinned in the
// unit (image/mkosi/mkosi.extra/usr/lib/systemd/system/uptime-kuma.service).
const UptimeKumaUnit = "uptime-kuma.service"

// UptimeKumaPort is where Kuma's web page listens (host networking).
const UptimeKumaPort = 3001

// NewUptimeKuma returns the "uptimekuma" section.
func NewUptimeKuma(env Env) *Addon[UptimeKumaSettings] {
	return New(Spec[UptimeKumaSettings]{
		Name: "uptimekuma", Title: "Uptime Kuma", Summary: "Checks that websites and devices respond, with alerts and status pages.", Unit: UptimeKumaUnit,
		Fields: []config.Field{
			{Key: "enabled", Label: "Run Uptime Kuma", Type: "bool",
				Help: "The first start downloads about 190 MB, so its page can take a few minutes to open. Create the first user there."},
		},
		Extra: func(_ context.Context, _ Env, s UptimeKumaSettings) any {
			if !s.Enabled {
				return nil
			}
			return webPage{Label: "Open Uptime Kuma", Port: UptimeKumaPort}
		},
	}, env)
}
