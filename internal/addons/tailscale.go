package addons

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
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
}

// TailscaleUnit is the packaged tailscaled unit.
const TailscaleUnit = "tailscaled.service"

var (
	tagRe = regexp.MustCompile(`^tag:[A-Za-z0-9-]+$`)
	urlRe = regexp.MustCompile(`^https?://[A-Za-z0-9.:/_-]+$`)
)

// NewTailscale returns the "tailscale" section.
func NewTailscale(env Env) *Addon[TailscaleSettings] {
	return New(Spec[TailscaleSettings]{
		Name: "tailscale", Title: "Tailscale", Unit: TailscaleUnit,
		Defaults: TailscaleSettings{AdvertiseTags: StringList{}},
		Fields: []config.Field{
			{Key: "enabled", Label: "Connect to Tailscale", Type: "bool", Help: "Lets you reach this device securely from anywhere, and lets it reach the orchestrator."},
			{Key: "auth_key", Label: "Auth key", Type: "password", Help: "Optional. Leave it empty to log in with a link instead: save, then use the Log in button above."},
			{Key: "hostname", Label: "Name on Tailscale", Type: "string", Placeholder: "Same as the device name"},
			{Key: "advertise_tags", Label: "Tags", Type: "list", Placeholder: "tag:roomnode", Advanced: true, Help: "One per line, like tag:roomnode."},
			{Key: "accept_routes", Label: "Use routes shared by other devices", Type: "bool", Advanced: true},
			{Key: "login_server", Label: "Login server", Type: "string", Advanced: true, Help: "Only for a self-hosted control server (Headscale)."},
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
			return nil
		},
		Plan: func(s TailscaleSettings, p Paths, _ FS) (Plan, error) {
			if s.AuthKey == "" {
				return Plan{}, nil
			}
			return Plan{Files: []File{{Path: path.Join(p.Dir, "authkey"), Data: []byte(s.AuthKey), Mode: 0o600}}}, nil
		},
		Apply: func(ctx context.Context, a ApplyArgs[TailscaleSettings]) error {
			if !a.Changed {
				if !a.First {
					return nil
				}
				// At startup, leave a connected Tailscale alone: `up --reset`
				// would replace preferences set outside roomnode.
				if st, err := tailscaleStatus(ctx, a.Env); err == nil && st.BackendState == "Running" {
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
		},
		Teardown: func(ctx context.Context, env Env, _ TailscaleSettings) error {
			_, err := env.Run.Run(ctx, "tailscale", "down")
			return err
		},
		Version: []string{"tailscale", "version"},
		Extra: func(ctx context.Context, env Env, _ TailscaleSettings) any {
			st, err := tailscaleStatus(ctx, env)
			if err != nil {
				return nil
			}
			return tailscaleExtra{BackendState: st.BackendState, DNSName: st.Self.DNSName, IPs: st.Self.TailscaleIPs, LoginURL: st.AuthURL}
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
	BackendState string   `json:"backend_state"`
	DNSName      string   `json:"dns_name,omitempty"`
	IPs          []string `json:"ips,omitempty"`
	LoginURL     string   `json:"login_url,omitempty"`
}

func (x tailscaleExtra) action() *Action {
	if x.LoginURL == "" || x.BackendState == "Running" || !strings.HasPrefix(x.LoginURL, "https://") {
		return nil
	}
	return &Action{Label: "Log in to Tailscale", URL: x.LoginURL}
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
	if s.AuthKey != "" {
		args = append(args, "--auth-key=file:"+keyFile)
	}
	return args
}
