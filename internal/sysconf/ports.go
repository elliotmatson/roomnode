package sysconf

// Network ports: every wired and Wi-Fi port gets its own settings, kept
// under flat keys ("eno1.ipv4", "wlp2s0.network") so each port is one
// block of fields on the dashboard's Network page.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/elliotmatson/roomnode/internal/config"
)

// Port is one network port's settings.
type Port struct {
	// IPv4 is "dhcp" (automatic), "static" or "off" (port not used).
	IPv4    string `json:"ipv4"`
	Address string `json:"address,omitempty"` // static: 192.168.1.50/24
	Gateway string `json:"gateway,omitempty"` // static
	DNS     string `json:"dns,omitempty"`     // static: servers, space or comma separated

	// VLANs are the IDs of the tagged networks on a wired port, e.g.
	// "20 30"; each has its own entry in Settings.Ports (VLANKey).
	VLANs string `json:"vlans,omitempty"`
	// Name is a VLAN's name on the dashboard, e.g. Audio.
	Name string `json:"name,omitempty"`

	// Wi-Fi only. Network "" is not connected.
	Network  string `json:"network,omitempty"`
	Hidden   bool   `json:"hidden,omitempty"`   // the network doesn't announce its name
	Password string `json:"password,omitempty"` // "" for an open network
}

// PortInfo is a network port found on the device.
type PortInfo struct {
	Name  string `json:"name"`  // eno1, wlp2s0
	WiFi  bool   `json:"wifi"`  // a Wi-Fi adapter
	Label string `json:"label"` // "Ethernet", "Ethernet (eno1)", "Wi-Fi", "Audio (VLAN 20)"
	// Set by Networks and Section.Ports: the name settings use (Name,
	// except for VLANs), and a VLAN's port and ID.
	Key    string `json:"key,omitempty"`
	Parent string `json:"parent,omitempty"`
	VLAN   int    `json:"vlan,omitempty"`
}

// SysNet is where the kernel lists network interfaces.
var SysNet = "/sys/class/net"

// PortList finds the device's physical network ports (not loopback,
// tunnels, bridges or VLANs), wired first. A variable so tests can replace it.
var PortList = func() []PortInfo {
	ents, err := os.ReadDir(SysNet)
	if err != nil {
		return nil
	}
	var out []PortInfo
	for _, e := range ents {
		n := e.Name()
		if !portRe.MatchString(n) {
			continue
		}
		dir := filepath.Join(SysNet, n)
		if _, err := os.Stat(filepath.Join(dir, "device")); err != nil {
			continue // virtual: no hardware behind it
		}
		_, w1 := os.Stat(filepath.Join(dir, "wireless"))
		_, w2 := os.Stat(filepath.Join(dir, "phy80211"))
		out = append(out, PortInfo{Name: n, WiFi: w1 == nil || w2 == nil})
	}
	return labelPorts(out)
}

// labelPorts sorts ports (wired first, then by name) and labels them.
func labelPorts(ps []PortInfo) []PortInfo {
	sort.SliceStable(ps, func(a, b int) bool {
		if ps[a].WiFi != ps[b].WiFi {
			return !ps[a].WiFi
		}
		return ps[a].Name < ps[b].Name
	})
	count := map[bool]int{}
	for _, p := range ps {
		count[p.WiFi]++
	}
	for i := range ps {
		kind := "Ethernet"
		if ps[i].WiFi {
			kind = "Wi-Fi"
		}
		ps[i].Label = kind
		if count[ps[i].WiFi] > 1 {
			ps[i].Label = kind + " (" + ps[i].Name + ")"
		}
	}
	return ps
}

// portRe is a kernel interface name without dots (dots are VLANs, and
// the separator in the settings' keys).
var portRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,15}$`)

// ValidPortName reports whether n can name a port.
func ValidPortName(n string) bool { return portRe.MatchString(n) && n != "lo" }

// Redacted stands for a stored Wi-Fi password in Get; sending it back in
// Set keeps the stored one.
const Redacted = "••••••••"

// OtherNetwork is the Network choice for a network typed in by name.
const OtherNetwork = "+other"

// Countries lists Wi-Fi countries (code and name) from the time zone
// database's iso3166.tab, sorted by name.
func Countries() []config.Option {
	countriesOnce.Do(func() {
		f, err := os.Open(filepath.Join(ZoneDir, "iso3166.tab"))
		if err != nil {
			return
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			code, name, ok := strings.Cut(sc.Text(), "\t")
			if ok && countryRe.MatchString(code) {
				countryList = append(countryList, config.Option{Value: code, Label: strings.TrimSpace(name)})
			}
		}
		sort.Slice(countryList, func(a, b int) bool { return countryList[a].Label < countryList[b].Label })
	})
	return countryList
}

var (
	countriesOnce sync.Once
	countryList   []config.Option
	countryRe     = regexp.MustCompile(`^[A-Z]{2}$`)
)

// ValidCountry reports whether c is a two-letter country code ("" is none).
func ValidCountry(c string) bool { return c == "" || countryRe.MatchString(c) }

// MarshalJSON writes the flat form: "name", "timezone", "main", "country"
// and "<port>.<setting>".
func (v Settings) MarshalJSON() ([]byte, error) {
	m := map[string]any{"name": v.Name, "timezone": v.Timezone, "main": v.Main, "country": v.Country}
	if l := v.legacy; l != nil {
		m["ipv4"], m["address"], m["gateway"], m["dns"] = l.IPv4, l.Address, l.Gateway, l.DNS
	}
	for n, p := range v.Ports {
		m[n+".ipv4"], m[n+".address"], m[n+".gateway"], m[n+".dns"] = p.IPv4, p.Address, p.Gateway, p.DNS
		if _, _, vlan := SplitVLAN(n); vlan {
			m[n+".name"] = p.Name
		} else if p.VLANs != "" || (v.wifi != nil && !v.wifi[n]) {
			m[n+".vlans"] = p.VLANs
		}
		if p.Network != "" || p.Password != "" || p.Hidden || v.wifi[n] {
			m[n+".network"], m[n+".password"] = p.Network, p.Password
			if p.Hidden {
				m[n+".network"], m[n+".other"] = OtherNetwork, p.Network
			}
		}
	}
	return json.Marshal(m)
}

// UnmarshalJSON reads the flat form, and the single-connection settings
// ("ipv4", "address", ...) of older versions.
func (v *Settings) UnmarshalJSON(b []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	str := func(k string, raw json.RawMessage) (string, error) {
		var s string
		if string(raw) == "null" {
			return "", nil
		}
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", fmt.Errorf("%s must be text", k)
		}
		return s, nil
	}
	*v = Settings{}
	others := map[string]string{}
	for k, raw := range m {
		val, err := str(k, raw)
		if err != nil {
			return err
		}
		switch k {
		case "name":
			v.Name = val
		case "timezone":
			v.Timezone = val
		case "main":
			v.Main = val
		case "country":
			v.Country = val
		case "ipv4", "address", "gateway", "dns":
			if v.legacy == nil {
				v.legacy = &Port{}
			}
			setPortKey(v.legacy, k, val)
		default:
			// "eno1.ipv4", or a VLAN's "eno1.20.ipv4".
			dot := strings.LastIndexByte(k, '.')
			if dot < 0 || !validPort(k[:dot]) {
				return fmt.Errorf("unknown setting %q", k)
			}
			port, key := k[:dot], k[dot+1:]
			_, _, vlan := SplitVLAN(port)
			if v.Ports == nil {
				v.Ports = map[string]Port{}
			}
			p := v.Ports[port]
			switch {
			case key == "ipv4" || key == "address" || key == "gateway" || key == "dns",
				vlan && key == "name",
				!vlan && (key == "vlans" || key == "network" || key == "password"):
				setPortKey(&p, key, val)
			case key == "other" && !vlan:
				others[port] = val
			default:
				return fmt.Errorf("unknown setting %q", k)
			}
			v.Ports[port] = p
		}
	}
	for n, p := range v.Ports {
		if p.Network == OtherNetwork {
			p.Network, p.Hidden = strings.TrimSpace(others[n]), true
			v.Ports[n] = p
		}
	}
	return nil
}

func setPortKey(p *Port, k, v string) {
	switch k {
	case "ipv4":
		p.IPv4 = v
	case "address":
		p.Address = v
	case "gateway":
		p.Gateway = v
	case "dns":
		p.DNS = v
	case "vlans":
		p.VLANs = v
	case "name":
		p.Name = v
	case "network":
		p.Network = v
	case "password":
		p.Password = v
	}
}

func (p *Port) normalize() {
	p.IPv4 = strings.TrimSpace(p.IPv4)
	if p.IPv4 == "" {
		p.IPv4 = "dhcp"
	}
	p.Address, p.Gateway, p.DNS = strings.TrimSpace(p.Address), strings.TrimSpace(p.Gateway), strings.TrimSpace(p.DNS)
	if p.IPv4 != "static" {
		p.Address, p.Gateway, p.DNS = "", "", ""
	}
	p.VLANs, p.Name = strings.TrimSpace(p.VLANs), strings.TrimSpace(p.Name)
	if p.Network == "" {
		p.Hidden = false
	}
}

// validate checks one port's settings.
func (p Port) validate(name string) error {
	switch p.IPv4 {
	case "dhcp", "off":
	case "static":
		if _, err := p.ipv4(); err != nil {
			return err
		}
	default:
		return fmt.Errorf(`%s: IP address must be "dhcp", "static" or "off"`, name)
	}
	if _, err := ParseVLANs(p.VLANs); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := checkVLANName(p.Name); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := CheckSSID(p.Network); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if p.Password != Redacted {
		if err := CheckWiFiPassword(p.Password); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func checkVLANName(s string) error {
	if utf8.RuneCountInString(s) > 32 || !utf8.ValidString(s) {
		return errors.New("a VLAN name is at most 32 characters")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return errors.New("the VLAN name has a control character")
		}
	}
	return nil
}

// CheckSSID checks a Wi-Fi network name ("" is none).
func CheckSSID(s string) error {
	if len(s) > 32 {
		return errors.New("a Wi-Fi network name is at most 32 bytes")
	}
	if !utf8.ValidString(s) {
		return errors.New("the Wi-Fi network name isn't valid text")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return errors.New("the Wi-Fi network name has a control character")
		}
	}
	return nil
}

// CheckWiFiPassword checks a WPA password: 8 to 63 characters, or 64 hex
// digits ("" is an open network).
func CheckWiFiPassword(s string) error {
	if s == "" {
		return nil
	}
	if len(s) == 64 {
		for _, r := range s {
			if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
				return errors.New("a 64-character Wi-Fi password must be hex digits")
			}
		}
		return nil
	}
	if len(s) < 8 || len(s) > 63 {
		return errors.New("a Wi-Fi password is 8 to 63 characters")
	}
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			return errors.New("a Wi-Fi password uses plain letters, numbers and symbols")
		}
	}
	return nil
}

// ipv4 is the port's IPv4 configuration, checked.
func (p Port) ipv4() (IPv4Config, error) {
	switch p.IPv4 {
	case "off":
		return IPv4Config{Method: "disabled"}, nil
	case "static":
	default:
		return IPv4Config{Method: "auto"}, nil
	}
	a, err := netip.ParsePrefix(p.Address)
	if err != nil || !a.Addr().Is4() || a.Bits() < 8 || a.Bits() > 32 {
		return IPv4Config{}, fmt.Errorf("address %q isn't valid: write it with its prefix, like 192.168.1.50/24", p.Address)
	}
	if a.Addr() == a.Masked().Addr() && a.Bits() < 31 {
		return IPv4Config{}, fmt.Errorf("%s is the network's own address, not a device address", a.Addr())
	}
	c := IPv4Config{Method: "manual", Address: a.String()}
	if p.Gateway != "" {
		g, err := netip.ParseAddr(p.Gateway)
		if err != nil || !g.Is4() {
			return IPv4Config{}, fmt.Errorf("gateway %q isn't an IPv4 address", p.Gateway)
		}
		if !a.Masked().Contains(g) {
			return IPv4Config{}, fmt.Errorf("gateway %s isn't on the %s network", g, a.Masked())
		}
		c.Gateway = g.String()
	}
	dns, err := ParseDNS(p.DNS)
	if err != nil {
		return IPv4Config{}, err
	}
	c.DNS = dns
	return c, nil
}

// WiFiNetwork is one network a Wi-Fi scan found.
type WiFiNetwork struct {
	SSID     string `json:"ssid"`
	Signal   int    `json:"signal"`   // 0-100
	Security string `json:"security"` // as nmcli shows it, e.g. "WPA2 WPA3"
	InUse    bool   `json:"in_use,omitempty"`
}

// keyMgmt picks the WPA key management for a network from what a scan
// saw: "sae" for WPA3-only networks, "wpa-psk" otherwise, "none" without
// a password.
func keyMgmt(password string, seen []WiFiNetwork, ssid string) string {
	if password == "" {
		return "none"
	}
	for _, n := range seen {
		if n.SSID == ssid && strings.Contains(n.Security, "WPA3") && !strings.Contains(n.Security, "WPA2") {
			return "sae"
		}
	}
	return "wpa-psk"
}

// PortConfig is what an Applier sets on one port.
type PortConfig struct {
	Device string     `json:"device"`
	WiFi   bool       `json:"wifi,omitempty"`
	IPv4   IPv4Config `json:"ipv4"` // Method "disabled": the port isn't used
	// Metric is the default route's metric; 0 leaves NetworkManager's
	// default. The main port gets MainMetric.
	Metric int `json:"metric,omitempty"`
	// VLAN is the ID of a tagged network on port Parent; Device is then
	// VLANDevice(Parent, VLAN).
	VLAN   int    `json:"vlan,omitempty"`
	Parent string `json:"parent,omitempty"`
	// NoDefault keeps internet traffic off a VLAN: no default route.
	NoDefault bool `json:"no_default,omitempty"`
	// Remove deletes a VLAN.
	Remove bool `json:"remove,omitempty"`
	// Trunk keeps a port that's off up without an address, for its VLANs.
	Trunk bool `json:"trunk,omitempty"`
	// Wi-Fi: SSID "" is not connected.
	SSID     string `json:"ssid,omitempty"`
	Hidden   bool   `json:"hidden,omitempty"`
	Password string `json:"password,omitempty"`
	KeyMgmt  string `json:"key_mgmt,omitempty"` // none, wpa-psk, sae
}

// MainMetric is the route metric of the main port: lower than
// NetworkManager's defaults (100 wired, 600 Wi-Fi), so it wins.
const MainMetric = 50

// key identifies what was applied to a port, to apply only changes.
func (c PortConfig) key() string {
	b, _ := json.Marshal(c)
	return string(bytes.TrimSpace(b))
}
