package addons

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"path"
	"reflect"
	"regexp"
	"strings"

	"github.com/elliotmatson/roomnode/internal/config"
)

// TailscaleSettings configures Tailscale.
type TailscaleSettings struct {
	Base
	AuthKey       string     `json:"auth_key"`
	Hostname      string     `json:"hostname"`
	AdvertiseTags StringList `json:"advertise_tags"`
	AcceptRoutes  bool       `json:"accept_routes"`
	LoginServer   string     `json:"login_server,omitempty"` // e.g. a Headscale URL

	// SubnetRouter lets tailnet devices reach Routes through this one;
	// turned on with no routes, it offers the networks its ports are on.
	// ExitNode offers it as an exit node.
	SubnetRouter Switch     `json:"subnet_router,omitempty"`
	Routes       StringList `json:"routes,omitempty"`
	ExitNode     bool       `json:"exit_node,omitempty"`

	// Sharing over Tailscale (tailscale_share.go): ShareOff, ShareTailnet
	// or SharePublic. HubService serves the Beszel hub as svc:<name>.
	ShareDashboard string `json:"share_dashboard,omitempty"`
	ShareCompanion string `json:"share_companion,omitempty"`
	ShareBeszelHub string `json:"share_beszel_hub,omitempty"`
	HubService     string `json:"hub_service,omitempty"`
	ShareKuma      string `json:"share_uptime_kuma,omitempty"`
}

// withoutSharing is s with the sharing settings cleared, to tell whether
// anything `tailscale up` uses changed.
func (s TailscaleSettings) withoutSharing() TailscaleSettings {
	s.ShareDashboard, s.ShareCompanion, s.ShareBeszelHub, s.HubService, s.ShareKuma = "", "", "", "", ""
	return s
}

var shareChoices = []config.Option{{Value: ShareOff, Label: "Off"}, {Value: ShareTailnet, Label: "Tailnet"}, {Value: SharePublic, Label: "Public (Funnel)"}}

// tailnetChoices are for apps Funnel has no port left for.
var tailnetChoices = []config.Option{{Value: ShareOff, Label: "Off"}, {Value: ShareTailnet, Label: "Tailnet"}}

// Switch is an on/off setting that also reads the subnet router's
// earlier choices ("local", "custom": on).
type Switch bool

// UnmarshalJSON implements json.Unmarshaler.
func (b *Switch) UnmarshalJSON(raw []byte) error {
	var v bool
	if err := json.Unmarshal(raw, &v); err == nil {
		*b = Switch(v)
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("want true or false")
	}
	*b = Switch(s != "" && s != "off" && s != "false")
	return nil
}

// maxRoutes bounds the routes.
const maxRoutes = 32

// forwarding reports whether s needs the kernel to forward packets.
func (s TailscaleSettings) forwarding() bool { return bool(s.SubnetRouter) || s.ExitNode }

// advertisedRoutes is what --advertise-routes gets.
func (s TailscaleSettings) advertisedRoutes() []string {
	if !s.SubnetRouter {
		return nil
	}
	return s.Routes
}

// LocalNetwork is a network one of the device's ports is on.
type LocalNetwork struct {
	Net  string // 10.0.42.0/24
	Port string // eno1
}

// LocalNetworks lists the IPv4 networks this device's network ports are
// on (not loopback, Tailscale or container bridges), e.g. 10.0.42.0/24 on
// eno1. It's a variable so tests can replace it.
var LocalNetworks = func() []LocalNetwork {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []LocalNetwork
	seen := map[string]bool{}
	for _, in := range ifs {
		if in.Flags&net.FlagUp == 0 || in.Flags&net.FlagLoopback != 0 || !physicalPort(in.Name) {
			continue
		}
		addrs, _ := in.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || ipn.IP.IsLinkLocalUnicast() || tailnetRange.Contains(ipn.IP) {
				continue
			}
			if ones, _ := ipn.Mask.Size(); ones >= 32 {
				continue // a single address, not a network
			}
			n := (&net.IPNet{IP: ipn.IP.Mask(ipn.Mask), Mask: ipn.Mask}).String()
			if !seen[n] {
				seen[n] = true
				out = append(out, LocalNetwork{Net: n, Port: in.Name})
			}
		}
	}
	return out
}

// tailnetRange is Tailscale's own address range (CGNAT, 100.64.0.0/10).
var tailnetRange = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// physicalPort reports whether an interface name is a network port rather
// than a tunnel or container bridge.
func physicalPort(name string) bool {
	for _, p := range []string{"tailscale", "podman", "cni", "veth", "docker", "br-", "virbr", "wg", "tun", "tap", "lo"} {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	return true
}

// routeChoices suggest the networks the device is on now.
func routeChoices() []config.Option {
	var out []config.Option
	for _, n := range LocalNetworks() {
		out = append(out, config.Option{Value: n.Net, Label: n.Net + " · " + n.Port})
	}
	return out
}

// TailscaleUnit is the packaged tailscaled unit.
const TailscaleUnit = "tailscaled.service"

var (
	tagRe = regexp.MustCompile(`^tag:[A-Za-z0-9-]+$`)
	urlRe = regexp.MustCompile(`^https?://[A-Za-z0-9.:/_-]+$`)
)

// NewTailscale returns the "tailscale" section.
func NewTailscale(env Env) *Addon[TailscaleSettings] {
	sh := &tailscaleShare{}
	targets := func() shareTargets {
		t := shareTargets{Dashboard: env.DashboardPort, Hub: BeszelHubPort, Kuma: UptimeKumaPort}
		if env.companionPort != nil {
			t.Companion = env.companionPort()
		}
		return t
	}
	return New(Spec[TailscaleSettings]{
		Name: "tailscale", Title: "Tailscale", Summary: "Remote access from anywhere, and the link to the orchestrator.", Unit: TailscaleUnit,
		Defaults: TailscaleSettings{AdvertiseTags: StringList{}},
		Fields: []config.Field{
			// Set by the page's Connect and Disconnect buttons.
			{Key: "enabled", Label: "Connect to Tailscale", Type: "bool", Hidden: true},
			{Key: "auth_key", Label: "Auth key", Type: "password", Hidden: true},
			{Key: "hostname", Label: "Name on Tailscale", Type: "string", Placeholder: "Same as the device name"},
			{Key: "subnet_router", Label: "Subnet router", Type: "bool",
				Help: "Lets devices on the tailnet reach the networks below through this one. Approve the routes in the Tailscale admin console."},
			{Key: "routes", Label: "Networks", Type: "chips", Choices: routeChoices(), Placeholder: "192.168.10.0/24", ShowIf: "subnet_router=on",
				Help: "This device's networks are suggested. Add another by its address and prefix."},
			{Key: "exit_node", Label: "Exit node", Type: "bool",
				Help: "Lets devices on the tailnet send all their internet traffic through this one. Approve it in the admin console."},
			{Key: "share_dashboard", Label: "Share dashboard", Type: "select", Choices: shareChoices,
				Help: "Shared apps get HTTPS on this device's Tailscale name. Public needs Funnel allowed in the tailnet policy."},
			{Key: "share_companion", Label: "Share Companion", Type: "select", Choices: shareChoices, Group: "companion", Help: "On port 8443."},
			{Key: "share_beszel_hub", Label: "Share Beszel hub", Type: "select", Choices: shareChoices, Group: "beszelhub", Help: "On port 10000."},
			{Key: "hub_service", Label: "Beszel hub service name", Type: "string", Placeholder: "beszel", Advanced: true, Group: "beszelhub",
				Help: "Optional. Shares the hub as the Tailscale Service svc:<name> instead. Define it in the admin console first; the device needs a tag. Tailnet only."},
			{Key: "share_uptime_kuma", Label: "Share Uptime Kuma", Type: "select", Choices: tailnetChoices, Group: "uptimekuma", Help: "On port 3443. Tailnet only: Funnel's three ports are taken."},
			{Key: "advertise_tags", Label: "Tags", Type: "list", Placeholder: "tag:roomnode", Advanced: true, Help: "One per line, like tag:roomnode."},
			{Key: "accept_routes", Label: "Use routes shared by other devices", Type: "bool", Advanced: true},
			{Key: "login_server", Label: "Login server", Type: "string", Advanced: true, Help: "Only for a self-hosted control server (Headscale)."},
		},
		// The networks the device is on can change (DHCP, a cable moved).
		Choices: func(TailscaleSettings) map[string][]config.Option {
			return map[string][]config.Option{"routes": routeChoices()}
		},
		Validate: func(s *TailscaleSettings) error {
			if s.AuthKey != "" {
				if err := safeText("auth_key", s.AuthKey, 256); err != nil {
					return err
				}
				if strings.ContainsAny(s.AuthKey, " \t") {
					return fmt.Errorf("auth_key must not contain spaces")
				}
			}
			if s.Hostname != "" && !labelRe.MatchString(s.Hostname) {
				return fmt.Errorf("hostname %q must be a single DNS label", s.Hostname)
			}
			for _, t := range s.AdvertiseTags {
				if !tagRe.MatchString(t) {
					return fmt.Errorf("tag %q must look like tag:name", t)
				}
			}
			if s.LoginServer != "" && !urlRe.MatchString(s.LoginServer) {
				return fmt.Errorf("login_server must be an http(s) URL")
			}
			if s.SubnetRouter && len(s.Routes) == 0 {
				for _, n := range LocalNetworks() {
					s.Routes = append(s.Routes, n.Net)
				}
				if len(s.Routes) == 0 {
					return fmt.Errorf("routes: add at least one network, like 192.168.10.0/24")
				}
			}
			if len(s.Routes) > maxRoutes {
				return fmt.Errorf("routes: at most %d networks", maxRoutes)
			}
			seen := map[string]bool{}
			clean := StringList{}
			for _, r := range s.Routes {
				n, err := cleanRoute(r)
				if err != nil {
					return fmt.Errorf("routes: %v", err)
				}
				if !seen[n] {
					seen[n] = true
					clean = append(clean, n)
				}
			}
			if len(s.Routes) > 0 {
				s.Routes = clean
			}
			for k, v := range map[string]string{"share_dashboard": s.ShareDashboard, "share_companion": s.ShareCompanion, "share_beszel_hub": s.ShareBeszelHub} {
				if err := validShare(k, v); err != nil {
					return err
				}
			}
			if err := validShare("share_uptime_kuma", s.ShareKuma); err != nil {
				return err
			}
			if s.ShareKuma == SharePublic {
				return fmt.Errorf("Uptime Kuma can only be shared with the tailnet")
			}
			s.HubService = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s.HubService)), "svc:")
			if s.HubService != "" {
				if !svcNameRe.MatchString(s.HubService) {
					return fmt.Errorf("hub_service %q must be a name like beszel: lowercase letters, numbers and dashes", s.HubService)
				}
				if s.ShareBeszelHub == SharePublic {
					return fmt.Errorf("a Tailscale Service can't be public; clear the service name or choose Tailnet")
				}
			}
			return nil
		},
		Plan: func(s TailscaleSettings, p Paths, _ FS) (Plan, error) {
			if s.AuthKey == "" {
				return Plan{}, nil
			}
			return Plan{Files: []File{{Path: path.Join(p.Dir, "authkey"), Data: []byte(s.AuthKey), Mode: 0o600}}}, nil
		},
		Apply: func(ctx context.Context, a ApplyArgs[TailscaleSettings]) error {
			// Routing needs the kernel to forward packets; the setting
			// doesn't survive a restart, so it's set at every start.
			if on := a.Next.forwarding(); a.First || on != a.Prev.forwarding() {
				if on || !a.First {
					if _, err := a.Env.Run.Run(ctx, "sysctl", ForwardingArgs(on)...); err != nil {
						return fmt.Errorf("turning packet forwarding %s: %w", map[bool]string{true: "on", false: "off"}[on], err)
					}
				}
			}
			if err := tailscaleUp(ctx, a); err != nil {
				return err
			}
			sh.apply(ctx, a, targets)
			return nil
		},
		Teardown: func(ctx context.Context, env Env, prev TailscaleSettings) error {
			_, err := env.Run.Run(ctx, "tailscale", "down")
			if prev.forwarding() {
				if _, ferr := env.Run.Run(ctx, "sysctl", ForwardingArgs(false)...); ferr != nil && err == nil {
					err = ferr
				}
			}
			return err
		},
		Version: []string{"tailscale", "version"},
		Extra: func(ctx context.Context, env Env, s TailscaleSettings) any {
			st, err := tailscaleStatus(ctx, env)
			if err != nil {
				return nil
			}
			x := tailscaleExtra{BackendState: st.BackendState, DNSName: st.Self.DNSName, IPs: st.Self.TailscaleIPs, LoginURL: st.AuthURL, ShareError: sh.lastErr()}
			if st.BackendState == "Running" {
				for _, r := range shareRules(s, targets()) {
					if u := r.url(st.Self.DNSName); u != "" {
						x.Shared = append(x.Shared, sharedApp{Name: r.name, URL: u, Public: r.mode == SharePublic})
					}
				}
			}
			return x
		},
		// A tailscaled that was already set up before roomnode counts as
		// on, so saving other settings never turns it off.
		Adopt: func(_ context.Context, _ Env, s TailscaleSettings) TailscaleSettings {
			s.Enabled = true
			return s
		},
		Redact: func(s TailscaleSettings) TailscaleSettings {
			if s.AuthKey != "" {
				s.AuthKey = Redacted
			}
			return s
		},
		KeepSecrets: func(n *TailscaleSettings, prev TailscaleSettings) {
			if n.AuthKey == Redacted {
				n.AuthKey = prev.AuthKey
			}
		},
	}, env)
}

// tailscaleUp runs `tailscale up` when settings it uses changed.
func tailscaleUp(ctx context.Context, a ApplyArgs[TailscaleSettings]) error {
	running := func() bool {
		st, err := tailscaleStatus(ctx, a.Env)
		return err == nil && st.BackendState == "Running"
	}
	switch {
	case !a.Changed && !a.First:
		return nil
	case !a.Changed || (!a.First && reflect.DeepEqual(a.Prev.withoutSharing(), a.Next.withoutSharing())):
		// At startup, leave a connected Tailscale alone: `up --reset`
		// would replace preferences set outside roomnode. A change to
		// sharing alone doesn't need `up` either.
		if running() {
			return nil
		}
	}
	_, err := a.Env.Run.Run(ctx, "tailscale", TailscaleUpArgs(a.Next, path.Join(a.Paths.Dir, "authkey"))...)
	if err != nil && a.Next.AuthKey == "" {
		// Without a key, `up` waits for an interactive login and
		// times out; the login link is then in `tailscale status`.
		if st, serr := tailscaleStatus(ctx, a.Env); serr == nil && (st.AuthURL != "" || st.BackendState == "Running") {
			return nil
		}
	}
	return err
}

type tailscaleStatusJSON struct {
	BackendState string
	AuthURL      string
	Self         struct {
		DNSName      string
		TailscaleIPs []string
	}
}

func tailscaleStatus(ctx context.Context, env Env) (tailscaleStatusJSON, error) {
	var st tailscaleStatusJSON
	out, err := env.Run.Run(ctx, "tailscale", "status", "--json", "--peers=false")
	if err != nil {
		return st, err
	}
	err = json.Unmarshal(out, &st)
	return st, err
}

type tailscaleExtra struct {
	BackendState string      `json:"backend_state"`
	DNSName      string      `json:"dns_name,omitempty"`
	IPs          []string    `json:"ips,omitempty"`
	LoginURL     string      `json:"login_url,omitempty"`
	Shared       []sharedApp `json:"shared,omitempty"`
	ShareError   string      `json:"share_error,omitempty"`
}

// sharedApp is an app shared over Tailscale, for the status.
type sharedApp struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Public bool   `json:"public,omitempty"`
}

func (x tailscaleExtra) action() *Action {
	if x.LoginURL == "" || x.BackendState == "Running" || !strings.HasPrefix(x.LoginURL, "https://") {
		return nil
	}
	return &Action{Label: "Log in to Tailscale", URL: x.LoginURL}
}

// ForwardingArgs are the sysctl arguments turning IPv4 and IPv6 packet
// forwarding on or off.
func ForwardingArgs(on bool) []string {
	v := "0"
	if on {
		v = "1"
	}
	return []string{"-w", "net.ipv4.ip_forward=" + v, "net.ipv6.conf.all.forwarding=" + v}
}

// cleanRoute checks a network for --advertise-routes and writes it in its
// plain form ("192.168.10.7/24" is "192.168.10.0/24").
func cleanRoute(r string) (string, error) {
	p, err := netip.ParsePrefix(strings.TrimSpace(r))
	if err != nil {
		return "", fmt.Errorf("%q is not a network like 192.168.10.0/24", r)
	}
	p = p.Masked()
	if p.Bits() == 0 {
		return "", fmt.Errorf("%q is every address; use Exit node for that", r)
	}
	return p.String(), nil
}

// TailscaleUpArgs builds the `tailscale up` arguments. --reset makes the
// settings declarative; the auth key is passed by file so it never appears
// in the process list.
func TailscaleUpArgs(s TailscaleSettings, keyFile string) []string {
	timeout := "--timeout=60s"
	if s.AuthKey == "" {
		timeout = "--timeout=5s" // just long enough to get a login link
	}
	args := []string{"up", "--reset", timeout, fmt.Sprintf("--accept-routes=%t", s.AcceptRoutes)}
	if s.Hostname != "" {
		args = append(args, "--hostname="+s.Hostname)
	}
	if len(s.AdvertiseTags) > 0 {
		args = append(args, "--advertise-tags="+strings.Join(s.AdvertiseTags, ","))
	}
	if s.LoginServer != "" {
		args = append(args, "--login-server="+s.LoginServer)
	}
	if r := s.advertisedRoutes(); len(r) > 0 {
		args = append(args, "--advertise-routes="+strings.Join(r, ","))
	}
	if s.ExitNode {
		args = append(args, "--advertise-exit-node")
	}
	if s.AuthKey != "" {
		args = append(args, "--auth-key=file:"+keyFile)
	}
	return args
}
