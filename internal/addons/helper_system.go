package addons

// System operations of the root helper, for the "system" section
// (internal/sysconf): the device name and time zone, and the wired
// network ports' settings. Like the rest of the helper these are fixed
// operations with checked inputs, not commands chosen by the client.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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

// NMDir is where NetworkManager keeps connections (the image's keyfile
// path, on the data partition).
var NMDir = "/var/lib/NetworkManager/system-connections"

// SysNet is where the kernel lists network interfaces.
var SysNet = "/sys/class/net"

func checkPort(c sysconf.PortConfig) error {
	hw := c.Device
	if c.VLAN != 0 || c.Parent != "" {
		hw = c.Parent
	}
	if !sysconf.ValidPortName(hw) {
		return fmt.Errorf("bad port name %q", hw)
	}
	if c.VLAN != 0 || c.Parent != "" {
		if !sysconf.ValidVLAN(c.VLAN) || c.Device != sysconf.VLANDevice(c.Parent, c.VLAN) {
			return fmt.Errorf("bad VLAN %d on %q", c.VLAN, c.Parent)
		}
		if c.WiFi || c.Trunk {
			return errors.New("a VLAN is on a wired port")
		}
		if c.Remove {
			return nil // its port may be gone
		}
	} else if c.Remove || c.NoDefault {
		return errors.New("only a VLAN can be removed or kept off the default route")
	}
	if c.Trunk && (c.WiFi || c.IPv4.Method != "disabled") {
		return errors.New("only a wired port that's off can be kept up for VLANs")
	}
	if _, err := os.Stat(filepath.Join(SysNet, hw, "device")); err != nil {
		return fmt.Errorf("no network port %q", hw)
	}
	if c.VLAN != 0 && isWiFi(hw) {
		return errors.New("a VLAN is on a wired port")
	}
	if c.IPv4.Method != "disabled" {
		if err := checkIPv4(c.IPv4); err != nil {
			return err
		}
	} else if c.IPv4.Address != "" || c.IPv4.Gateway != "" || len(c.IPv4.DNS) > 0 {
		return errors.New("a port that's off takes no address")
	}
	if c.Metric < 0 || c.Metric > 10000 {
		return fmt.Errorf("bad route metric %d", c.Metric)
	}
	if !c.WiFi {
		if c.SSID != "" || c.Password != "" || c.Hidden || c.KeyMgmt != "" {
			return errors.New("Wi-Fi settings on a wired port")
		}
		return nil
	}
	if err := sysconf.CheckSSID(c.SSID); err != nil {
		return err
	}
	if err := sysconf.CheckWiFiPassword(c.Password); err != nil {
		return err
	}
	switch {
	case c.SSID == "" && (c.Password != "" || c.KeyMgmt != ""):
		return errors.New("a Wi-Fi password without a network")
	case c.SSID == "":
	case c.KeyMgmt == "none" && c.Password == "", (c.KeyMgmt == "wpa-psk" || c.KeyMgmt == "sae") && c.Password != "":
	default:
		return fmt.Errorf("bad Wi-Fi security %q", c.KeyMgmt)
	}
	return nil
}

func isWiFi(dev string) bool {
	for _, f := range []string{"wireless", "phy80211"} {
		if _, err := os.Stat(filepath.Join(SysNet, dev, f)); err == nil {
			return true
		}
	}
	return false
}

// setPort applies one port's settings: wired ports through nmcli on their
// connection, VLANs and Wi-Fi as a keyfile (so the password never appears on a
// command line).
func (h *Helper) setPort(ctx context.Context, data []byte) error {
	var c sysconf.PortConfig
	if err := json.Unmarshal(data, &c); err != nil {
		return err
	}
	if err := checkPort(c); err != nil {
		return err
	}
	if c.WiFi {
		return h.setWiFi(ctx, c)
	}
	if c.VLAN != 0 {
		return h.setVLAN(ctx, c)
	}
	uuid, err := h.portConnection(ctx, c.Device)
	if err != nil {
		return err
	}
	if c.IPv4.Method == "disabled" && !c.Trunk {
		if _, err := h.Run.Run(ctx, "nmcli", "connection", "modify", uuid, "connection.autoconnect", "no"); err != nil {
			return err
		}
		h.Run.Run(ctx, "nmcli", "connection", "down", uuid) // not up: nothing to do
		return nil
	}
	metric := "-1"
	if c.Metric > 0 {
		metric = strconv.Itoa(c.Metric)
	}
	ignoreDNS := "no"
	if c.IPv4.Method == "manual" && len(c.IPv4.DNS) > 0 {
		ignoreDNS = "yes"
	}
	ipv6 := "auto"
	if c.Trunk { // up, with no address of its own
		ipv6 = "disabled"
	}
	args := []string{"connection", "modify", uuid, "connection.autoconnect", "yes", "ipv4.method", c.IPv4.Method,
		"ipv4.addresses", c.IPv4.Address, "ipv4.gateway", c.IPv4.Gateway,
		"ipv4.dns", strings.Join(c.IPv4.DNS, " "), "ipv4.ignore-auto-dns", ignoreDNS, "ipv4.route-metric", metric, "ipv6.method", ipv6}
	if _, err := h.Run.Run(ctx, "nmcli", args...); err != nil {
		return err
	}
	if !hasCarrier(c.Device) {
		return nil // no cable: NetworkManager brings it up when one is plugged in
	}
	_, err = h.Run.Run(ctx, "nmcli", "--wait", "20", "connection", "up", uuid)
	return err
}

func hasCarrier(dev string) bool {
	b, err := os.ReadFile(filepath.Join(SysNet, dev, "carrier"))
	return err == nil && strings.TrimSpace(string(b)) == "1"
}

// portConnection finds the wired connection of a port: the one active on
// it, else roomnode's own for it, else a new one.
func (h *Helper) portConnection(ctx context.Context, dev string) (string, error) {
	out, err := h.Run.Run(ctx, "nmcli", "-t", "-f", "UUID,TYPE,DEVICE", "connection", "show", "--active")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(strings.TrimSpace(line), ":")
		if len(f) == 3 && f[1] == "802-3-ethernet" && f[2] == dev && uuidRe.MatchString(f[0]) {
			return f[0], nil
		}
	}
	name := "roomnode-" + dev
	out, err = h.Run.Run(ctx, "nmcli", "-t", "-f", "UUID,NAME", "connection", "show")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if uuid, n, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && n == name && uuidRe.MatchString(uuid) {
			return uuid, nil
		}
	}
	uuid := portUUID(dev)
	_, err = h.Run.Run(ctx, "nmcli", "connection", "add", "type", "ethernet", "ifname", dev, "con-name", name, "connection.uuid", uuid)
	return uuid, err
}

// portUUID is a fixed UUID for roomnode's connection on a port.
func portUUID(dev string) string {
	sum := sha256.Sum256([]byte("roomnode-port:" + dev))
	b := sum[:16]
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// keyfileValue escapes a value for a NetworkManager keyfile (GLib key
// file syntax).
func keyfileValue(s string) string {
	var b strings.Builder
	for i, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == ' ' && i == 0:
			b.WriteString(`\s`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// writeIPv4 writes a keyfile's [ipv4] section.
func writeIPv4(b *strings.Builder, c sysconf.PortConfig) {
	method := c.IPv4.Method
	if method == "" || method == "disabled" {
		method = "auto"
	}
	fmt.Fprintf(b, "[ipv4]\nmethod=%s\n", method)
	if c.IPv4.Address != "" {
		a := c.IPv4.Address
		if c.IPv4.Gateway != "" {
			a += "," + c.IPv4.Gateway
		}
		fmt.Fprintf(b, "address1=%s\n", a)
	}
	if len(c.IPv4.DNS) > 0 {
		fmt.Fprintf(b, "dns=%s;\nignore-auto-dns=%t\n", strings.Join(c.IPv4.DNS, ";"), method == "manual")
	}
	if c.Metric > 0 {
		fmt.Fprintf(b, "route-metric=%d\n", c.Metric)
	}
	if c.NoDefault {
		b.WriteString("never-default=true\n")
		if method == "auto" { // nor its DNS servers for everything
			b.WriteString("ignore-auto-dns=true\n")
		}
	}
}

// setVLAN writes a VLAN's connection as a keyfile, loads it and connects
// (or disconnects), or removes it. NetworkManager makes the interface.
func (h *Helper) setVLAN(ctx context.Context, c sysconf.PortConfig) error {
	name := "roomnode-" + c.Device
	uuid := portUUID("vlan:" + sysconf.VLANKey(c.Parent, c.VLAN))
	if c.Remove {
		out, err := h.Run.Run(ctx, "nmcli", "-t", "-f", "UUID", "connection", "show")
		if err != nil {
			return err
		}
		for _, l := range strings.Split(string(out), "\n") {
			if strings.TrimSpace(l) == uuid {
				_, err = h.Run.Run(ctx, "nmcli", "connection", "delete", uuid)
				return err
			}
		}
		return nil
	}
	on := c.IPv4.Method != "disabled"
	var b strings.Builder
	fmt.Fprintf(&b, "[connection]\nid=%s\nuuid=%s\ntype=vlan\ninterface-name=%s\nautoconnect=%t\n\n", name, uuid, c.Device, on)
	fmt.Fprintf(&b, "[vlan]\nflags=1\nid=%d\nparent=%s\n\n", c.VLAN, c.Parent)
	writeIPv4(&b, c)
	b.WriteString("\n[ipv6]\nmethod=auto\n")
	if c.NoDefault {
		b.WriteString("never-default=true\nignore-auto-dns=true\n")
	}
	path := filepath.Join(NMDir, name+".nmconnection")
	if err := h.FS.WriteFile(path, []byte(b.String()), 0o600, ""); err != nil {
		return err
	}
	if _, err := h.Run.Run(ctx, "nmcli", "connection", "load", path); err != nil {
		return err
	}
	if !on {
		h.Run.Run(ctx, "nmcli", "connection", "down", uuid) // not up: nothing to do
		return nil
	}
	if !hasCarrier(c.Parent) {
		return nil // no cable: it comes up with the port
	}
	_, err := h.Run.Run(ctx, "nmcli", "--wait", "20", "connection", "up", uuid)
	return err
}

// setWiFi writes the port's Wi-Fi connection as a keyfile, loads it and
// connects (or disconnects).
func (h *Helper) setWiFi(ctx context.Context, c sysconf.PortConfig) error {
	name := "roomnode-wifi-" + c.Device
	uuid := portUUID("wifi:" + c.Device)
	on := c.SSID != "" && c.IPv4.Method != "disabled"
	var b strings.Builder
	fmt.Fprintf(&b, "[connection]\nid=%s\nuuid=%s\ntype=wifi\ninterface-name=%s\nautoconnect=%t\n\n", name, uuid, c.Device, on)
	fmt.Fprintf(&b, "[wifi]\nmode=infrastructure\nssid=%s\nhidden=%t\n\n", keyfileValue(c.SSID), c.Hidden)
	if c.SSID != "" && c.KeyMgmt != "none" {
		fmt.Fprintf(&b, "[wifi-security]\nkey-mgmt=%s\npsk=%s\n\n", c.KeyMgmt, keyfileValue(c.Password))
	}
	writeIPv4(&b, c)
	b.WriteString("\n[ipv6]\nmethod=auto\n")
	path := filepath.Join(NMDir, name+".nmconnection")
	if err := h.FS.WriteFile(path, []byte(b.String()), 0o600, ""); err != nil {
		return err
	}
	if _, err := h.Run.Run(ctx, "nmcli", "connection", "load", path); err != nil {
		return err
	}
	if !on {
		h.Run.Run(ctx, "nmcli", "connection", "down", uuid) // not up: nothing to do
		return nil
	}
	_, err := h.Run.Run(ctx, "nmcli", "--wait", "30", "connection", "up", uuid)
	return err
}

// wifiScan lists the networks a Wi-Fi port sees.
func (h *Helper) wifiScan(ctx context.Context, dev string) ([]sysconf.WiFiNetwork, error) {
	if !sysconf.ValidPortName(dev) {
		return nil, fmt.Errorf("bad port name %q", dev)
	}
	out, err := h.Run.Run(ctx, "nmcli", "-t", "-f", "IN-USE,SSID,SIGNAL,SECURITY", "device", "wifi", "list", "ifname", dev, "--rescan", "auto")
	if err != nil {
		return nil, err
	}
	return parseWiFiList(string(out)), nil
}

// parseWiFiList reads nmcli's terse wifi list: fields split by ':', with
// ':' and '\' in values escaped by a backslash.
func parseWiFiList(out string) []sysconf.WiFiNetwork {
	var nets []sysconf.WiFiNetwork
	seen := map[string]int{}
	for _, line := range strings.Split(out, "\n") {
		var f []string
		var cur strings.Builder
		esc := false
		for _, r := range line {
			switch {
			case esc:
				cur.WriteRune(r)
				esc = false
			case r == '\\':
				esc = true
			case r == ':':
				f = append(f, cur.String())
				cur.Reset()
			default:
				cur.WriteRune(r)
			}
		}
		f = append(f, cur.String())
		if len(f) != 4 || f[1] == "" {
			continue
		}
		sig, _ := strconv.Atoi(f[2])
		n := sysconf.WiFiNetwork{SSID: f[1], Signal: sig, Security: strings.TrimSpace(f[3]), InUse: strings.TrimSpace(f[0]) == "*"}
		if i, ok := seen[n.SSID]; ok { // one entry per network: the strongest access point
			if n.Signal > nets[i].Signal {
				nets[i].Signal = n.Signal
			}
			nets[i].InUse = nets[i].InUse || n.InUse
			continue
		}
		seen[n.SSID] = len(nets)
		nets = append(nets, n)
	}
	return nets
}

// setWiFiCountry sets the regulatory domain ("" or "00": world).
func (h *Helper) setWiFiCountry(ctx context.Context, code string) error {
	if code == "" {
		code = "00"
	}
	if code != "00" && !sysconf.ValidCountry(code) {
		return fmt.Errorf("bad country %q", code)
	}
	_, err := h.Run.Run(ctx, "iw", "reg", "set", code)
	return err
}
