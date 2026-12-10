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
	Name string
	// Timezone is an IANA zone such as America/Chicago; "" is UTC.
	Timezone string
	// Main is the port internet traffic goes out of when several are
	// connected; "" leaves it to NetworkManager (wired before Wi-Fi).
	Main string
	// Country is the Wi-Fi country (ISO 3166 code), which sets the
	// channels and power allowed. "" is the world-safe default.
	Country string
	// Ports are the network ports' settings, by interface name. A port
	// with no entry keeps NetworkManager's automatic settings.
	Ports map[string]Port

	legacy *Port           // single-connection settings of older versions
	wifi   map[string]bool // Wi-Fi ports, so Get shows their fields
}

// IPv4Config is a port's IPv4 configuration as an Applier sets it.
type IPv4Config struct {
	Method  string   `json:"method"` // "auto", "manual" or "disabled"
	Address string   `json:"address,omitempty"`
	Gateway string   `json:"gateway,omitempty"`
	DNS     []string `json:"dns,omitempty"`
}

// Applier makes changes as root.
type Applier interface {
	// ApplyIdentity applies the hostname and timezone files in the state
	// directory (re-running the boot script).
	ApplyIdentity(ctx context.Context) error
	// SetPort sets one network port's settings.
	SetPort(ctx context.Context, c PortConfig) error
	// ScanWiFi lists the Wi-Fi networks a port can see.
	ScanWiFi(ctx context.Context, device string) ([]WiFiNetwork, error)
	// SetWiFiCountry sets the Wi-Fi country ("" for the default).
	SetWiFiCountry(ctx context.Context, code string) error
}

// ConfirmWithin is how long new network settings have to be confirmed.
var ConfirmWithin = 3 * time.Minute

// ApplyDelay lets the dashboard's reply reach the browser before the
// address changes.
var ApplyDelay = 2 * time.Second

// scanEvery is how old a Wi-Fi scan may get before the page asks again.
var scanEvery = 30 * time.Second

// Status is the section's live status.
type Status struct {
	Hostname string `json:"hostname"`
	Timezone string `json:"timezone"`
	// Pending: new network settings wait to be confirmed until this time;
	// then the previous ones come back.
	PendingUntil *time.Time `json:"pending_until,omitempty"`
	Error        string     `json:"error,omitempty"`
	Applier      bool       `json:"can_apply"`
	Ports        []PortInfo `json:"ports,omitempty"`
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
	applied  map[string]string // port -> PortConfig key last applied
	scans    map[string][]WiFiNetwork
	scanned  map[string]time.Time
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
	s := &Section{stateDir: stateDir, apply: apply, log: log.With("component", "system"),
		applied: map[string]string{}, scans: map[string][]WiFiNetwork{}, scanned: map[string]time.Time{}}
	s.applyNet = s.applyNetwork
	return s
}

func (s *Section) Name() string  { return "system" }
func (s *Section) Title() string { return "Device" }

// Dashboard groups. Each port's fields are in group PortGroup(name).
const (
	GroupIdentity = "identity"
	GroupNetwork  = "network"
)

// PortGroup is the dashboard group of a port's fields.
func PortGroup(port string) string { return "port-" + port }

func (s *Section) Fields() []config.Field {
	zones := []config.Option{{Value: "", Label: "UTC"}}
	for _, z := range Zones() {
		zones = append(zones, config.Option{Value: z, Label: strings.ReplaceAll(z, "_", " ")})
	}
	fs := []config.Field{
		{Group: GroupIdentity, Key: "name", Label: "Device name", Type: "string", Placeholder: hostname(),
			Help: "Shown on the network and in AirPlay, e.g. room-101. Letters, numbers and dashes. Blank for the automatic name."},
		{Group: GroupIdentity, Key: "timezone", Label: "Time zone", Type: "select", Choices: zones,
			Help: "For the clock on the idle screen and schedules."},
	}
	ports := PortList()
	if len(ports) > 1 {
		main := []config.Option{{Value: "", Label: "Automatic (wired first)"}}
		for _, p := range ports {
			main = append(main, config.Option{Value: p.Name, Label: p.Label})
		}
		fs = append(fs, config.Field{Group: GroupNetwork, Key: "main", Label: "Main port", Type: "select", Choices: main,
			Help: "When several ports are connected, internet traffic goes out this one."})
	}
	country := false
	for _, p := range ports {
		g, k := PortGroup(p.Name), func(f string) string { return p.Name + "." + f }
		if p.WiFi {
			fs = append(fs,
				config.Field{Group: g, Key: k("network"), Label: "Network", Type: "select", Choices: s.networkChoices(p.Name)},
				config.Field{Group: g, Key: k("other"), Label: "Network name", Type: "string", ShowIf: k("network") + "=" + OtherNetwork,
					Help: "For a network that doesn't show its name."},
				config.Field{Group: g, Key: k("password"), Label: "Password", Type: "password", Help: "Blank for an open network."},
			)
			if !country {
				country = true
				fs = append(fs, config.Field{Group: g, Key: "country", Label: "Country", Type: "select",
					Choices: append([]config.Option{{Value: "", Label: "Not set"}}, Countries()...),
					Help:    "Sets the Wi-Fi channels allowed here."})
			}
		}
		fs = append(fs,
			config.Field{Group: g, Key: k("ipv4"), Label: "IP address", Type: "select", Required: true,
				Choices: []config.Option{{Value: "dhcp", Label: "Automatic (DHCP)"}, {Value: "static", Label: "Fixed address"}, {Value: "off", Label: "Off"}}},
			config.Field{Group: g, Key: k("address"), Label: "Address and prefix", Type: "string", Placeholder: "192.168.1.50/24",
				ShowIf: k("ipv4") + "=static", Help: "The /24 is the network size (255.255.255.0)."},
			config.Field{Group: g, Key: k("gateway"), Label: "Gateway (router)", Type: "string", Placeholder: "192.168.1.1",
				ShowIf: k("ipv4") + "=static"},
			config.Field{Group: g, Key: k("dns"), Label: "DNS servers", Type: "string", Placeholder: "192.168.1.1 1.1.1.1",
				ShowIf: k("ipv4") + "=static", Help: "One or more, separated by spaces."},
		)
	}
	return fs
}

// networkChoices lists the Wi-Fi networks a port can join: the one set,
// what the last scan saw (strongest first), and Other. It starts a new
// scan when the last one is old.
func (s *Section) networkChoices(port string) []config.Option {
	s.mu.Lock()
	cur := s.cur.Ports[port]
	seen := append([]WiFiNetwork(nil), s.scans[port]...)
	stale := time.Since(s.scanned[port]) > scanEvery
	if stale && s.apply != nil {
		s.scanned[port] = time.Now()
		go s.scan(port)
	}
	s.mu.Unlock()
	out := []config.Option{{Value: "", Label: "Not connected"}}
	have := map[string]bool{"": true}
	if cur.Network != "" && !cur.Hidden {
		out = append(out, config.Option{Value: cur.Network, Label: cur.Network})
		have[cur.Network] = true
	}
	sort.SliceStable(seen, func(a, b int) bool { return seen[a].Signal > seen[b].Signal })
	for _, n := range seen {
		if have[n.SSID] {
			continue
		}
		have[n.SSID] = true
		label := n.SSID
		if n.Security == "" {
			label += " (open)"
		}
		out = append(out, config.Option{Value: n.SSID, Label: label})
	}
	return append(out, config.Option{Value: OtherNetwork, Label: "Other network…"})
}

func (s *Section) scan(port string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	nets, err := s.apply.ScanWiFi(ctx, port)
	if err != nil {
		s.log.Warn("wifi scan", "port", port, "err", err)
		return
	}
	s.mu.Lock()
	s.scans[port] = nets
	s.scanned[port] = time.Now()
	s.mu.Unlock()
}

// Get returns the settings with Wi-Fi passwords hidden.
func (s *Section) Get() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.cur.clone()
	for n, p := range v.Ports {
		if p.Password != "" {
			p.Password = Redacted
			v.Ports[n] = p
		}
	}
	v.wifi = map[string]bool{}
	for _, p := range PortList() {
		v.wifi[p.Name] = p.WiFi
	}
	return v
}

// Persist returns the settings to store, passwords included.
func (s *Section) Persist() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur.clone()
}

func (v Settings) clone() Settings {
	out := v
	out.Ports = make(map[string]Port, len(v.Ports))
	for n, p := range v.Ports {
		out.Ports[n] = p
	}
	return out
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
	st := Status{Hostname: hostname(), Timezone: s.cur.Timezone, Applier: s.apply != nil, Ports: PortList()}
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
	if v.Main != "" && !ValidPortName(v.Main) {
		errs = append(errs, fmt.Errorf("main port %q isn't a port name", v.Main))
	}
	if !ValidCountry(v.Country) {
		errs = append(errs, fmt.Errorf("country %q isn't a two-letter country code", v.Country))
	}
	names := make([]string, 0, len(v.Ports))
	for n := range v.Ports {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := v.Ports[n].validate(n); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (v *Settings) normalize() {
	v.Name = CleanName(v.Name)
	v.Timezone = strings.TrimSpace(v.Timezone)
	if v.Timezone == "UTC" {
		v.Timezone = ""
	}
	v.Main = strings.TrimSpace(v.Main)
	v.Country = strings.ToUpper(strings.TrimSpace(v.Country))
	// Settings from before several ports were the wired connection's:
	// they belong to the main wired port.
	if l := v.legacy; l != nil && len(v.Ports) == 0 {
		target := v.Main
		if target == "" {
			for _, p := range PortList() {
				if !p.WiFi {
					target = p.Name
					break
				}
			}
		}
		if target != "" {
			v.Ports = map[string]Port{target: *l}
			v.legacy = nil
		}
	} else {
		v.legacy = nil
	}
	if v.legacy != nil {
		v.legacy.normalize()
	}
	for n, p := range v.Ports {
		p.normalize()
		v.Ports[n] = p
	}
}

// desired is what each configured port should be set to. seen are Wi-Fi
// scan results, to pick WPA2 or WPA3.
func (v Settings) desired(seen map[string][]WiFiNetwork) map[string]PortConfig {
	wifi := map[string]bool{}
	for _, p := range PortList() {
		wifi[p.Name] = p.WiFi
	}
	out := map[string]PortConfig{}
	add := func(n string, p Port) {
		c, err := p.ipv4()
		if err != nil {
			return
		}
		pc := PortConfig{Device: n, WiFi: wifi[n], IPv4: c}
		if n == v.Main {
			pc.Metric = MainMetric
		}
		if pc.WiFi {
			pc.SSID, pc.Hidden, pc.Password = p.Network, p.Hidden, p.Password
			if pc.SSID != "" {
				pc.KeyMgmt = keyMgmt(p.Password, seen[n], p.Network)
			}
		}
		out[n] = pc
	}
	for n, p := range v.Ports {
		add(n, p)
	}
	if _, ok := out[v.Main]; v.Main != "" && !ok {
		add(v.Main, Port{IPv4: "dhcp"})
	}
	return out
}

func (v Settings) netKey() string {
	b, _ := json.Marshal(struct {
		Main  string
		Ports map[string]Port
	}{v.Main, v.Ports})
	return string(b)
}

// MarkLoaded ends loading: Set calls before it (the saved config, at start)
// write the name and time zone files but apply nothing, since the boot
// script and NetworkManager already have them; later ones apply changes.
// The Wi-Fi country isn't kept across restarts, so it's set again here.
func (s *Section) MarkLoaded() {
	s.mu.Lock()
	s.loaded = true
	for n, c := range s.cur.desired(s.scans) {
		s.applied[n] = c.key()
	}
	country := s.cur.Country
	s.mu.Unlock()
	if country != "" && s.apply != nil && hasWiFi() {
		go s.setCountry(country)
	}
}

func hasWiFi() bool {
	for _, p := range PortList() {
		if p.WiFi {
			return true
		}
	}
	return false
}

func (s *Section) setCountry(code string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.apply.SetWiFiCountry(ctx, code); err != nil {
		s.log.Warn("wifi country", "country", code, "err", err)
	}
}

// Set implements config.Section.
func (s *Section) Set(raw json.RawMessage) error {
	var next Settings
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &next); err != nil {
			return fmt.Errorf("system settings: %w", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A password sent back hidden is the one stored.
	for n, p := range next.Ports {
		if p.Password == Redacted {
			p.Password = s.cur.Ports[n].Password
			next.Ports[n] = p
		}
	}
	next.normalize()
	if err := next.Validate(); err != nil {
		return err
	}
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
	if !first && prev.Country != next.Country && s.apply != nil {
		go s.setCountry(next.Country)
	}
	if !first && prev.netKey() != next.netKey() {
		if s.apply == nil {
			s.cur.Main, s.cur.Ports = prev.Main, prev.Ports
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

// applyNetwork sets the ports whose settings changed since they were
// last applied.
func (s *Section) applyNetwork(v Settings) {
	s.mu.Lock()
	want := v.desired(s.scans)
	var todo []PortConfig
	for n, c := range want {
		if s.applied[n] != c.key() {
			todo = append(todo, c)
		}
	}
	// A port no longer main goes back to the default metric.
	for n := range s.applied {
		if _, ok := want[n]; !ok {
			todo = append(todo, PortConfig{Device: n, IPv4: IPv4Config{Method: "auto"}})
		}
	}
	s.mu.Unlock()
	sort.Slice(todo, func(a, b int) bool { return todo[a].Device < todo[b].Device })
	var errs []error
	for _, c := range todo {
		if err := s.apply.SetPort(context.Background(), c); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.Device, err))
			continue
		}
		s.mu.Lock()
		if _, ok := want[c.Device]; ok {
			s.applied[c.Device] = c.key()
		} else {
			delete(s.applied, c.Device)
		}
		s.mu.Unlock()
		s.log.Info("network port set", "port", c.Device, "ipv4", c.IPv4.Method, "address", c.IPv4.Address, "wifi", c.SSID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := errors.Join(errs...); err != nil {
		s.lastErr = fmt.Errorf("couldn't change the network settings: %w", err)
		s.log.Warn("set ports", "err", err)
		return
	}
	s.lastErr = nil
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
	p := s.prevNet.clone()
	s.cur.Main, s.cur.Ports = p.Main, p.Ports
	cur := s.cur.clone()
	s.mu.Unlock()
	s.log.Warn("new network settings not confirmed in time; going back")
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
