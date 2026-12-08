package addons

// System operations of the root helper, for the "system" section
// (internal/sysconf): the device name and time zone, and the wired
// connection's IPv4 settings. Like the rest of the helper these are fixed
// operations with checked inputs, not commands chosen by the client.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"

	"github.com/elliotmatson/roomnode/internal/sysconf"
)

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// SetHostnameScript is the image's boot script that applies the name and
// time zone files in /var/lib/roomnode.
const SetHostnameScript = "/usr/lib/roomnode/set-hostname"

func (h *Helper) applyIdentity(ctx context.Context) error {
	if _, err := h.Run.Run(ctx, SetHostnameScript); err != nil {
		return err
	}
	// Avahi announces the name it started with.
	return h.Services.Restart(ctx, "avahi-daemon.service")
}

// checkIPv4 validates an IPv4Config as sysconf would have.
func checkIPv4(c sysconf.IPv4Config) error {
	switch c.Method {
	case "auto":
		if c.Address != "" || c.Gateway != "" || len(c.DNS) > 0 {
			return errors.New("automatic IPv4 takes no address")
		}
		return nil
	case "manual":
	default:
		return fmt.Errorf("unknown IPv4 method %q", c.Method)
	}
	p, err := netip.ParsePrefix(c.Address)
	if err != nil || !p.Addr().Is4() || p.String() != c.Address {
		return fmt.Errorf("bad address %q", c.Address)
	}
	if c.Gateway != "" {
		if g, err := netip.ParseAddr(c.Gateway); err != nil || !g.Is4() || g.String() != c.Gateway {
			return fmt.Errorf("bad gateway %q", c.Gateway)
		}
	}
	if len(c.DNS) > 8 {
		return errors.New("too many DNS servers")
	}
	for _, d := range c.DNS {
		if a, err := netip.ParseAddr(d); err != nil || !a.Is4() || a.String() != d {
			return fmt.Errorf("bad DNS server %q", d)
		}
	}
	return nil
}

// wiredConnection finds the NetworkManager connection to change: the
// active wired one, else any wired one.
func (h *Helper) wiredConnection(ctx context.Context) (string, error) {
	for _, args := range [][]string{
		{"-t", "-f", "UUID,TYPE", "connection", "show", "--active"},
		{"-t", "-f", "UUID,TYPE", "connection", "show"},
	} {
		out, err := h.Run.Run(ctx, "nmcli", args...)
		if err != nil {
			return "", err
		}
		for _, line := range strings.Split(string(out), "\n") {
			uuid, typ, ok := strings.Cut(strings.TrimSpace(line), ":")
			if ok && typ == "802-3-ethernet" && uuidRe.MatchString(uuid) {
				return uuid, nil
			}
		}
	}
	return "", errors.New("no wired network connection found")
}

func (h *Helper) setIPv4(ctx context.Context, data []byte) error {
	var c sysconf.IPv4Config
	if err := json.Unmarshal(data, &c); err != nil {
		return err
	}
	if err := checkIPv4(c); err != nil {
		return err
	}
	uuid, err := h.wiredConnection(ctx)
	if err != nil {
		return err
	}
	args := []string{"connection", "modify", uuid, "ipv4.method", c.Method,
		"ipv4.addresses", c.Address, "ipv4.gateway", c.Gateway,
		"ipv4.dns", strings.Join(c.DNS, " "), "ipv4.ignore-auto-dns", "no"}
	if c.Method == "manual" && len(c.DNS) > 0 {
		args[len(args)-1] = "yes"
	}
	if _, err := h.Run.Run(ctx, "nmcli", args...); err != nil {
		return err
	}
	_, err = h.Run.Run(ctx, "nmcli", "--wait", "20", "connection", "up", uuid)
	return err
}
