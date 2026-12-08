// Package sysconf is the "system" config section: the device's name, time
// zone and IPv4 network settings.
//
// /etc is rebuilt from the image on every boot, so the name and time zone
// are kept in the state directory (hostname, timezone), where the image's
// boot script (/usr/lib/roomnode/set-hostname) applies them early in boot.
// NetworkManager keeps its connections on the data partition.
//
// Changes need root, so they go through an Applier (roomnode-helper's
// fixed operations). A new fixed address must be confirmed from the
// dashboard within ConfirmWithin, or the previous network settings come
// back, so a typo can't lock everyone out.
package sysconf

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
)

// Settings is the "system" section.
type Settings struct {
	// Name is the device's name on the network (its hostname). "" keeps
	// the automatic roomnode-xxxxxx name.
	Name string `json:"name"`
	// Timezone is an IANA zone such as America/Chicago; "" is UTC.
	Timezone string `json:"timezone"`
	// IPv4 is "dhcp" (automatic) or "static".
	IPv4    string `json:"ipv4"`
	Address string `json:"address"` // static: 192.168.1.50/24
	Gateway string `json:"gateway"` // static
	DNS     string `json:"dns"`     // static: servers, space or comma separated
}

// IPv4Config is what an Applier sets on the wired connection.
type IPv4Config struct {
	Method  string   `json:"method"` // "auto" or "manual"
	Address string   `json:"address,omitempty"`
	Gateway string   `json:"gateway,omitempty"`
	DNS     []string `json:"dns,omitempty"`
}

// Applier makes changes as root.
type Applier interface {
	// ApplyIdentity applies the hostname and timezone files in the state
	// directory (re-running the boot script).
	ApplyIdentity(ctx context.Context) error
	// SetIPv4 sets the wired connection's IPv4 settings.
	SetIPv4(ctx context.Context, c IPv4Config) error
}

// ConfirmWithin is how long a new fixed address has to be confirmed.
var ConfirmWithin = 3 * time.Minute

// ApplyDelay lets the dashboard's reply reach the browser before the
// address changes.
var ApplyDelay = 2 * time.Second

// Status is the section's live status.
type Status struct {
	Hostname string `json:"hostname"`
	Timezone string `json:"timezone"`
	// Pending: new network settings wait to be confirmed until this time;
	// then the previous ones come back.
	PendingUntil *time.Time `json:"pending_until,omitempty"`
	Error        string     `json:"error,omitempty"`
	Applier      bool       `json:"can_apply"`
}

// Section implements config.Section and config.Schema.
type Section struct {
	stateDir string
	apply    Applier
	log      *slog.Logger
	// OnName is called after the name changes (the AirPlay name follows it).
	OnName func()
	// OnRevert is called with the settings after unconfirmed network
	// settings were undone (to save them).
	OnRevert func(Settings)

	mu       sync.Mutex
	cur      Settings
	loaded   bool
	prevNet  Settings // network settings to go back to
	pending  *time.Timer
	until    time.Time
	lastErr  error
	applyNet func(Settings) // replaced in tests
}

var (
	_ config.Section = (*Section)(nil)
	_ config.Schema  = (*Section)(nil)
)

// New returns the section. apply may be nil: the settings are then shown
// but can't be changed (no root helper).
func New(stateDir string, apply Applier, log *slog.Logger) *Section {
	if log == nil {
		log = slog.Default()
	}
	s := &Section{stateDir: stateDir, apply: apply, log: log.With("component", "system"), cur: Settings{IPv4: "dhcp"}}
	s.applyNet = s.applyNetwork
	return s
}

func (s *Section) Name() string  { return "system" }
func (s *Section) Title() string { return "Device" }

// Dashboard groups.
const (
	GroupIdentity = "identity"
	GroupNetwork  = "network"
)

func (s *Section) Fields() []config.Field {
	zones := []config.Option{{Value: "", Label: "UTC"}}
	for _, z := range Zones() {
		zones = append(zones, config.Option{Value: z, Label: strings.ReplaceAll(z, "_", " ")})
	}
	return []config.Field{
		{Group: GroupIdentity, Key: "name", Label: "Device name", Type: "string", Placeholder: hostname(),
			Help: "How this device appears on the network and in the AirPlay list, e.g. room-101. Letters, numbers and dashes; spaces become dashes. Leave blank for the automatic name."},
		{Group: GroupIdentity, Key: "timezone", Label: "Time zone", Type: "select", Choices: zones,
			Help: "For the clock on the idle screen and schedules."},
		{Group: GroupNetwork, Key: "ipv4", Label: "IP address", Type: "select", Required: true,
			Choices: []config.Option{{Value: "dhcp", Label: "Automatic (DHCP)"}, {Value: "static", Label: "Fixed address"}}},
		{Group: GroupNetwork, Key: "address", Label: "Address and prefix", Type: "string", Placeholder: "192.168.1.50/24",
			Help: "Fixed address only. The /24 is the network size (255.255.255.0)."},
		{Group: GroupNetwork, Key: "gateway", Label: "Gateway (router)", Type: "string", Placeholder: "192.168.1.1",
			Help: "Fixed address only."},
		{Group: GroupNetwork, Key: "dns", Label: "DNS servers", Type: "string", Placeholder: "192.168.1.1 1.1.1.1",
			Help: "Fixed address only. One or more, separated by spaces."},
	}
}

func (s *Section) Get() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

// Zone returns the configured time zone ("UTC" when none is set).
func (s *Section) Zone() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.Timezone == "" {
		return "UTC"
	}
	return s.cur.Timezone
}

// Pending reports whether new network settings wait to be confirmed, and
// until when.
func (s *Section) Pending() (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.until, s.pending != nil
}

func (s *Section) Status() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Hostname: hostname(), Timezone: s.cur.Timezone, Applier: s.apply != nil}
	if st.Timezone == "" {
		st.Timezone = "UTC"
	}
	if s.pending != nil {
		u := s.until
		st.PendingUntil = &u
	}
	if s.lastErr != nil {
		st.Error = s.lastErr.Error()
	}
	return st
}

var (
	nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	zoneRe = regexp.MustCompile(`^[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+){0,2}$`)
)

// CleanName turns what a person typed into a hostname: lower case, spaces
// and underscores as dashes, other characters dropped.
func CleanName(n string) string {
	n = strings.ToLower(strings.TrimSpace(n))
	var b strings.Builder
	for _, r := range n {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		case r == ' ' || r == '_' || r == '.':
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	for strings.Contains(out, "--") {
		out = strings.ReplaceAll(out, "--", "-")
	}
	if len(out) > 63 {
		out = strings.TrimRight(out[:63], "-")
	}
	return out
}

// ValidZone reports whether z is a time zone this device knows.
func ValidZone(z string) bool {
	if z == "" || z == "UTC" {
		return true
	}
	if !zoneRe.MatchString(z) || strings.Contains(z, "..") {
		return false
	}
	_, err := time.LoadLocation(z)
	return err == nil
}

// ParseDNS splits a DNS server list and checks each is an IP address.
func ParseDNS(s string) ([]string, error) {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		a, err := netip.ParseAddr(f)
		if err != nil || !a.Is4() {
			return nil, fmt.Errorf("DNS server %q isn't an IPv4 address", f)
		}
		out = append(out, a.String())
	}
	return out, nil
}

// Validate checks settings (after normalize). Messages are for the dashboard.
func (v Settings) Validate() error {
	var errs []error
	if v.Name != "" && !nameRe.MatchString(v.Name) {
		errs = append(errs, fmt.Errorf("device name %q can't be used: use letters, numbers and dashes", v.Name))
	}
	if !ValidZone(v.Timezone) {
		errs = append(errs, fmt.Errorf("time zone %q isn't one this device knows", v.Timezone))
	}
	switch v.IPv4 {
	case "dhcp":
	case "static":
		if _, err := v.ipv4(); err != nil {
			errs = append(errs, err)
		}
	default:
		errs = append(errs, errors.New(`IP address must be "dhcp" or "static"`))
	}
	return errors.Join(errs...)
}

// ipv4 is the static configuration, checked.
func (v Settings) ipv4() (IPv4Config, error) {
	if v.IPv4 != "static" {
		return IPv4Config{Method: "auto"}, nil
	}
	p, err := netip.ParsePrefix(v.Address)
	if err != nil || !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 32 {
		return IPv4Config{}, fmt.Errorf("address %q isn't valid: write it with its prefix, like 192.168.1.50/24", v.Address)
	}
	if p.Addr() == p.Masked().Addr() && p.Bits() < 31 {
		return IPv4Config{}, fmt.Errorf("%s is the network's own address, not a device address", p.Addr())
	}
	c := IPv4Config{Method: "manual", Address: p.String()}
	if v.Gateway != "" {
		g, err := netip.ParseAddr(v.Gateway)
		if err != nil || !g.Is4() {
			return IPv4Config{}, fmt.Errorf("gateway %q isn't an IPv4 address", v.Gateway)
		}
		if !p.Masked().Contains(g) {
			return IPv4Config{}, fmt.Errorf("gateway %s isn't on the %s network", g, p.Masked())
		}
		c.Gateway = g.String()
	}
	dns, err := ParseDNS(v.DNS)
	if err != nil {
		return IPv4Config{}, err
	}
	c.DNS = dns
	return c, nil
}

func (v *Settings) normalize() {
	v.Name = CleanName(v.Name)
	v.Timezone = strings.TrimSpace(v.Timezone)
	if v.Timezone == "UTC" {
		v.Timezone = ""
	}
	if v.IPv4 == "" {
		v.IPv4 = "dhcp"
	}
	v.Address, v.Gateway, v.DNS = strings.TrimSpace(v.Address), strings.TrimSpace(v.Gateway), strings.TrimSpace(v.DNS)
}

func (v Settings) netKey() string {
	if v.IPv4 != "static" {
		return "dhcp"
	}
	c, _ := v.ipv4()
	b, _ := json.Marshal(c)
	return string(b)
}

// MarkLoaded ends loading: Set calls before it (the saved config, at start)
// write the name and time zone files but apply nothing, since the boot
// script and NetworkManager already have them; later ones apply changes.
func (s *Section) MarkLoaded() {
	s.mu.Lock()
	s.loaded = true
	s.mu.Unlock()
}

// Set implements config.Section.
func (s *Section) Set(raw json.RawMessage) error {
	next := Settings{IPv4: "dhcp"}
	if len(raw) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&next); err != nil {
			return fmt.Errorf("system settings: %w", err)
		}
	}
	next.normalize()
	if err := next.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, first := s.cur, !s.loaded
	s.cur = next

	if first || prev.Name != next.Name || prev.Timezone != next.Timezone {
		if err := s.writeIdentity(next); err != nil {
			s.lastErr = err
			return err
		}
		if !first && s.apply != nil {
			if err := s.apply.ApplyIdentity(context.Background()); err != nil {
				s.lastErr = fmt.Errorf("couldn't apply the name or time zone: %w", err)
				s.log.Warn("apply identity", "err", err)
			} else {
				s.lastErr = nil
			}
			if prev.Name != next.Name && s.OnName != nil {
				go s.OnName()
			}
		}
	}
	if !first && prev.netKey() != next.netKey() {
		if s.apply == nil {
			s.cur = Settings{Name: next.Name, Timezone: next.Timezone, IPv4: prev.IPv4, Address: prev.Address, Gateway: prev.Gateway, DNS: prev.DNS}
			return errors.New("network settings can't be changed on this device")
		}
		if s.pending == nil {
			s.prevNet = prev
		}
		s.startPendingLocked(next)
	}
	return nil
}

// startPendingLocked applies next's network settings shortly and arms the
// revert timer. Caller holds mu.
func (s *Section) startPendingLocked(next Settings) {
	if s.pending != nil {
		s.pending.Stop()
	}
	s.until = time.Now().Add(ConfirmWithin)
	s.pending = time.AfterFunc(ConfirmWithin, s.revert)
	go func() {
		time.Sleep(ApplyDelay)
		s.applyNet(next)
	}()
}

func (s *Section) applyNetwork(v Settings) {
	c, err := v.ipv4()
	if err == nil {
		err = s.apply.SetIPv4(context.Background(), c)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.lastErr = fmt.Errorf("couldn't change the network settings: %w", err)
		s.log.Warn("set ipv4", "err", err)
		return
	}
	s.lastErr = nil
	s.log.Info("network settings changed", "ipv4", v.IPv4, "address", v.Address)
}

// Confirm keeps new network settings.
func (s *Section) Confirm() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		return false
	}
	s.pending.Stop()
	s.pending = nil
	s.log.Info("network settings confirmed")
	return true
}

// revert puts the previous network settings back.
func (s *Section) revert() {
	s.mu.Lock()
	if s.pending == nil {
		s.mu.Unlock()
		return
	}
	s.pending = nil
	p := s.prevNet
	s.cur.IPv4, s.cur.Address, s.cur.Gateway, s.cur.DNS = p.IPv4, p.Address, p.Gateway, p.DNS
	cur := s.cur
	s.mu.Unlock()
	s.log.Warn("new network settings not confirmed in time; going back", "ipv4", cur.IPv4)
	s.applyNet(cur)
	if s.OnRevert != nil {
		s.OnRevert(cur)
	}
}

// writeIdentity writes the files the boot script reads. Caller holds mu.
func (s *Section) writeIdentity(v Settings) error {
	if s.stateDir == "" {
		return nil
	}
	if err := writeOrRemove(filepath.Join(s.stateDir, "hostname"), v.Name); err != nil {
		return err
	}
	return writeOrRemove(filepath.Join(s.stateDir, "timezone"), v.Timezone)
}

func writeOrRemove(p, v string) error {
	if v == "" {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(v+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}

var (
	zonesOnce sync.Once
	zoneList  []string
)

// ZoneDir is where the time zone database is.
var ZoneDir = "/usr/share/zoneinfo"

// Zones lists the time zones (from zone1970.tab, else zone.tab), sorted.
func Zones() []string {
	zonesOnce.Do(func() {
		seen := map[string]bool{}
		for _, tab := range []string{"zone1970.tab", "zone.tab"} {
			f, err := os.Open(filepath.Join(ZoneDir, tab))
			if err != nil {
				continue
			}
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				line := sc.Text()
				if strings.HasPrefix(line, "#") {
					continue
				}
				if f := strings.Split(line, "\t"); len(f) >= 3 && zoneRe.MatchString(f[2]) {
					seen[f[2]] = true
				}
			}
			f.Close()
			if len(seen) > 0 {
				break
			}
		}
		for z := range seen {
			zoneList = append(zoneList, z)
		}
		sort.Strings(zoneList)
	})
	return zoneList
}
