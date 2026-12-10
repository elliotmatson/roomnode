package addons

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Sharing apps over Tailscale ("tailscale serve"). Each app is either off,
// shared with the tailnet, or public on the internet (Funnel). Apps are
// served on this device's own Tailscale name with HTTPS, one port each
// (Companion breaks under a sub-path). The Beszel hub can instead be a
// Tailscale Service (svc:<name>), a tailnet-wide name for the one hub a
// site runs; Funnel doesn't work with Services.
//
// roomnode owns the device's serve config: every apply resets it and adds
// the shared apps again, so it always matches the settings.

const (
	ShareOff     = ""
	ShareTailnet = "tailnet"
	SharePublic  = "public"
)

// Ports on the Tailscale name. Funnel allows only 443, 8443 and 10000.
const (
	shareDashboardPort = 443
	shareCompanionPort = 8443
	shareHubPort       = 10000
	// Uptime Kuma is tailnet only: Funnel has no port left. Not 3001,
	// which Kuma itself listens on for all addresses.
	shareKumaPort = 3443
)

var svcNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// shareTargets are the local ports of the apps that can be shared.
type shareTargets struct {
	Dashboard, Companion, Hub, Kuma int
}

type shareRule struct {
	name    string // shown in the status
	mode    string // ShareTailnet or SharePublic
	port    int    // on the Tailscale name; 443 for a service
	service string // svc name without "svc:", or ""
	target  int    // local port
}

func shareRules(s TailscaleSettings, t shareTargets) []shareRule {
	var r []shareRule
	add := func(name, mode string, port, target int, service string) {
		if mode != ShareOff && target > 0 {
			r = append(r, shareRule{name: name, mode: mode, port: port, service: service, target: target})
		}
	}
	add("Dashboard", s.ShareDashboard, shareDashboardPort, t.Dashboard, "")
	add("Companion", s.ShareCompanion, shareCompanionPort, t.Companion, "")
	if s.HubService != "" {
		add("Beszel hub", s.ShareBeszelHub, 443, t.Hub, s.HubService)
	} else {
		add("Beszel hub", s.ShareBeszelHub, shareHubPort, t.Hub, "")
	}
	if s.ShareKuma == ShareTailnet {
		add("Uptime Kuma", s.ShareKuma, shareKumaPort, t.Kuma, "")
	}
	return r
}

func (r shareRule) args() []string {
	target := "http://127.0.0.1:" + strconv.Itoa(r.target)
	if r.service != "" {
		return []string{"serve", "--service=svc:" + r.service, "--https=443", target}
	}
	verb := "serve"
	if r.mode == SharePublic {
		verb = "funnel"
	}
	return []string{verb, "--bg", "--https=" + strconv.Itoa(r.port), target}
}

// url is where the app is reached, from this device's MagicDNS name
// ("room-101.tailnet.ts.net.").
func (r shareRule) url(dnsName string) string {
	host := strings.TrimSuffix(dnsName, ".")
	if host == "" {
		return ""
	}
	if r.service != "" {
		_, suffix, ok := strings.Cut(host, ".")
		if !ok {
			return ""
		}
		return "https://" + r.service + "." + suffix + "/"
	}
	if r.port == 443 {
		return "https://" + host + "/"
	}
	return fmt.Sprintf("https://%s:%d/", host, r.port)
}

// shareCommands are the tailscale commands that make the serve config match
// next. A service prev advertised and next doesn't is turned off first
// (its error is ignored: reset may already have removed it).
func shareCommands(prev, next TailscaleSettings, t shareTargets) (cleanup, apply [][]string) {
	if prev.HubService != "" && (prev.HubService != next.HubService || next.ShareBeszelHub == ShareOff) {
		cleanup = append(cleanup, []string{"serve", "--service=svc:" + prev.HubService, "--https=443", "off"})
	}
	apply = append(apply, []string{"serve", "reset"})
	for _, r := range shareRules(next, t) {
		apply = append(apply, r.args())
	}
	return cleanup, apply
}

func sharingChanged(prev, next TailscaleSettings) bool {
	return prev.ShareDashboard != next.ShareDashboard || prev.ShareCompanion != next.ShareCompanion ||
		prev.ShareBeszelHub != next.ShareBeszelHub || prev.HubService != next.HubService ||
		prev.ShareKuma != next.ShareKuma
}

func validShare(key, v string) error {
	switch v {
	case ShareOff, ShareTailnet, SharePublic:
		return nil
	}
	return fmt.Errorf("%s must be off, tailnet or public", key)
}

// tailscaleShare remembers the last sharing error for the status.
type tailscaleShare struct {
	mu  sync.Mutex
	err string
	gen int // bumped by each apply, so an older background wait gives up
}

func (sh *tailscaleShare) setErr(err error) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.err = ""
	if err != nil {
		sh.err = err.Error()
	}
}

func (sh *tailscaleShare) lastErr() string {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.err
}

// sync runs the commands; a failure is kept for the status rather than
// failing the save, since Tailscale itself is up by then.
func (sh *tailscaleShare) sync(ctx context.Context, env Env, cleanup, apply [][]string) {
	for _, c := range cleanup {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		_, _ = env.Run.Run(cctx, "tailscale", c...)
		cancel()
	}
	for _, c := range apply {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		out, err := env.Run.Run(cctx, "tailscale", c...)
		cancel()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			sh.setErr(fmt.Errorf("couldn't share over Tailscale (tailscale %s): %s", strings.Join(c, " "), msg))
			if env.Log != nil {
				env.Log.Warn("tailscale sharing", "cmd", strings.Join(c, " "), "err", err, "out", msg)
			}
			return
		}
	}
	sh.setErr(nil)
}

// apply brings the serve config in line with a.Next. Before Tailscale is
// connected (waiting for a login) it waits in the background, for up to
// 30 minutes, and then uses the settings current at that time.
func (sh *tailscaleShare) apply(ctx context.Context, a ApplyArgs[TailscaleSettings], targets func() shareTargets) {
	if !a.Next.Enabled || !sharingChanged(a.Prev, a.Next) {
		return
	}
	sh.mu.Lock()
	sh.gen++
	gen := sh.gen
	sh.mu.Unlock()
	prev := a.Prev
	if st, err := tailscaleStatus(ctx, a.Env); err == nil && st.BackendState == "Running" {
		cleanup, cmds := shareCommands(prev, a.Next, targets())
		sh.sync(ctx, a.Env, cleanup, cmds)
		return
	}
	go func() {
		deadline := time.Now().Add(30 * time.Minute)
		for time.Now().Before(deadline) {
			time.Sleep(10 * time.Second)
			sh.mu.Lock()
			stale := sh.gen != gen
			sh.mu.Unlock()
			if stale {
				return
			}
			bg := context.Background()
			if st, err := tailscaleStatus(bg, a.Env); err == nil && st.BackendState == "Running" {
				next := a.Next
				if a.Self != nil {
					next = a.Self()
				}
				cleanup, cmds := shareCommands(prev, next, targets())
				sh.sync(bg, a.Env, cleanup, cmds)
				return
			}
		}
	}()
}
