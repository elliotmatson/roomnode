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
			{Key: "enabled", Label: "Enabled", Type: "bool"},
			{Key: "auth_key", Label: "Auth key", Type: "password", Help: "tskey-auth-...; only needed to join the tailnet"},
			{Key: "hostname", Label: "Hostname", Type: "string", Help: "Optional; defaults to the device hostname"},
			{Key: "advertise_tags", Label: "Advertise tags", Type: "text", Help: "One per line, e.g. tag:roomnode"},
			{Key: "accept_routes", Label: "Accept routes", Type: "bool"},
			{Key: "login_server", Label: "Login server", Type: "string", Help: "Optional control server URL (Headscale)"},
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
			if !a.Changed && !a.First {
				return nil
			}
			_, err := a.Env.Run.Run(ctx, "tailscale", TailscaleUpArgs(a.Next, path.Join(a.Paths.Dir, "authkey"))...)
			return err
		},
		Teardown: func(ctx context.Context, env Env, _ TailscaleSettings) error {
			_, err := env.Run.Run(ctx, "tailscale", "down")
			return err
		},
		Version: []string{"tailscale", "version"},
		Extra: func(ctx context.Context, env Env, _ TailscaleSettings) any {
			out, err := env.Run.Run(ctx, "tailscale", "status", "--json", "--peers=false")
			if err != nil {
				return nil
			}
			var st struct {
				BackendState string
				Self         struct {
					DNSName      string
					TailscaleIPs []string
				}
			}
			if json.Unmarshal(out, &st) != nil {
				return nil
			}
			return map[string]any{"backend_state": st.BackendState, "dns_name": st.Self.DNSName, "ips": st.Self.TailscaleIPs}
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

// TailscaleUpArgs builds the `tailscale up` arguments. --reset makes the
// settings declarative; the auth key is passed by file so it never appears
// in the process list.
func TailscaleUpArgs(s TailscaleSettings, keyFile string) []string {
	args := []string{"up", "--reset", "--timeout=60s", fmt.Sprintf("--accept-routes=%t", s.AcceptRoutes)}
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
