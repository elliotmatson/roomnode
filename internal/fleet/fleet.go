// Package fleet is the device side of the roomnode orchestrator: it enrolls
// with a token, heartbeats status, pulls the desired config document and
// applies it through a ConfigStore, and hands update instructions to an
// Updater. Its own settings are the config.Section named "fleet".
package fleet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// ConfigStore is the device's config document (one JSON object keyed by
// config.Section name). The internal/store package satisfies it at wiring time.
type ConfigStore interface {
	Export() (json.RawMessage, error)
	// Import applies a whole or partial document; sections not present are left alone.
	Import(json.RawMessage) error
}

// Updater installs an OS update bundle.
type Updater interface {
	Install(ctx context.Context, u fleetapi.Update) error
}

// ErrUpdatesNotConfigured is returned by NoUpdater.
var ErrUpdatesNotConfigured = errors.New("fleet: OS updates are not configured on this device")

// NoUpdater rejects every update; the orchestrator records the failure.
type NoUpdater struct{}

func (NoUpdater) Install(context.Context, fleetapi.Update) error { return ErrUpdatesNotConfigured }

// RAUCUpdater runs `rauc install <bundle-url>`. RAUC verifies the bundle
// signature itself. The new slot is active after the next reboot; Reboot, if
// set, is called after a successful install.
type RAUCUpdater struct {
	Path   string // default "rauc"
	Reboot func()
}

func (r RAUCUpdater) Install(ctx context.Context, u fleetapi.Update) error {
	p := r.Path
	if p == "" {
		p = "rauc"
	}
	out, err := exec.CommandContext(ctx, p, "install", u.BundleURL).CombinedOutput()
	if err != nil {
		return fmt.Errorf("rauc install: %v: %s", err, bytes.TrimSpace(out))
	}
	if r.Reboot != nil {
		go r.Reboot()
	}
	return nil
}

// Settings are the "fleet" section's values.
type Settings struct {
	Enabled         bool   `json:"enabled"`
	URL             string `json:"url"`                  // orchestrator base URL, https://... recommended
	EnrollmentToken string `json:"enrollment_token"`     // only needed until enrolled
	CACert          string `json:"ca_cert,omitempty"`    // optional PEM CA bundle to trust instead of system roots
	PinSHA256       string `json:"pin_sha256,omitempty"` // optional hex SHA-256 of the server leaf cert's SubjectPublicKeyInfo
}

// Options wire the client into the agent.
type Options struct {
	// CredentialPath is where the device credential is kept, inside the
	// writable state dir, e.g. /var/lib/roomnode/fleet-credential.json.
	CredentialPath string
	Store          ConfigStore
	Updater        Updater // nil = NoUpdater
	Version        string
	Model          string // optional; defaults to DMI/devicetree probe
	// Status callbacks; any may be nil.
	CurrentSource func() string
	Addons        func() map[string]string
	IPs           func() []string        // default: non-loopback interface addresses
	Screen        func() fleetapi.Screen // live on-screen detail (connected, resolution, AirPlay)
	ListSources   func() []fleetapi.Source

	// Remote control from the orchestrator (command channel). Any may be
	// nil; the device then reports it can't do that and the orchestrator
	// greys the button out.
	SelectSource func(name string) error
	Identify     func() error
	// Restart restarts roomnoded and Reboot reboots the device. Both are
	// called after the command has been acknowledged.
	Restart func() error
	Reboot  func() error
	// Snapshot returns a small JPEG of the screen for the orchestrator's
	// preview. It is only called while someone is looking, or on request.
	Snapshot func(ctx context.Context) ([]byte, error)
	// Sections is the device's config store: its sections' schemas are
	// reported to the orchestrator for settings forms, and set_section
	// commands go through Set (which validates and persists). *store.Store
	// satisfies it.
	Sections SectionStore

	Logger *slog.Logger
	// Interval is the default heartbeat interval (the server may override). Default 30s.
	Interval time.Duration
	// MaxBackoff caps error backoff. Default 5m.
	MaxBackoff time.Duration
}

// Credential is persisted after enrollment.
type Credential struct {
	URL      string `json:"url"`
	DeviceID string `json:"device_id"`
	APIKey   string `json:"api_key"`
}

// Client is the fleet client and the "fleet" config section.
type Client struct {
	opts Options
	log  *slog.Logger

	mu       sync.Mutex
	settings Settings
	cred     *Credential
	applied  string // applied config version
	lastErr  string
	lastOK   time.Time
	wake     chan struct{}

	// Command channel state (see commands.go).
	features     map[string]bool // advertised by the orchestrator in the last heartbeat
	schemaSent   string          // hash of the last schema report the server acknowledged
	watchUntil   time.Time       // upload previews until then
	previewEvery time.Duration
	cmdWake      chan struct{}
	previewWake  chan struct{}
}

// SectionStore is the subset of the device config store the command
// channel uses.
type SectionStore interface {
	Sections() []config.Section
	Set(name string, raw json.RawMessage) error
}

// New returns a Client. Call Run to start it.
func New(opts Options) *Client {
	if opts.Updater == nil {
		opts.Updater = NoUpdater{}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Interval <= 0 {
		opts.Interval = 30 * time.Second
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = 5 * time.Minute
	}
	if opts.IPs == nil {
		opts.IPs = localIPs
	}
	if opts.Model == "" {
		opts.Model = probeModel()
	}
	c := &Client{opts: opts, log: opts.Logger.With("component", "fleet"), wake: make(chan struct{}, 1),
		cmdWake: make(chan struct{}, 1), previewWake: make(chan struct{}, 1), previewEvery: 4 * time.Second}
	c.cred, _ = c.loadCred()
	return c
}

// ---- config.Section ----

var _ config.Section = (*Client)(nil)
var _ config.Schema = (*Client)(nil)

func (c *Client) Name() string  { return "fleet" }
func (c *Client) Title() string { return "Fleet orchestrator" }

func (c *Client) Get() any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.settings
}

// redacted stands in for the enrollment token in the public view.
const redacted = "********"

// Public is Get with the enrollment token masked, for the dashboard and API.
// roomnoded's masked wrapper uses it; Get stays the persisted value.
func (c *Client) Public() any {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.settings
	if s.EnrollmentToken != "" {
		s.EnrollmentToken = redacted
	}
	return s
}

func (c *Client) Set(raw json.RawMessage) error {
	var s Settings
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return fmt.Errorf("fleet: %w", err)
	}
	s.URL = strings.TrimRight(strings.TrimSpace(s.URL), "/")
	if s.Enabled {
		u, err := url.Parse(s.URL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return errors.New("fleet: url must be an http(s) URL")
		}
	}
	if s.CACert != "" && !x509.NewCertPool().AppendCertsFromPEM([]byte(s.CACert)) {
		return errors.New("fleet: ca_cert contains no PEM certificates")
	}
	if s.PinSHA256 != "" {
		if b, err := hex.DecodeString(strings.ReplaceAll(s.PinSHA256, ":", "")); err != nil || len(b) != 32 {
			return errors.New("fleet: pin_sha256 must be 64 hex characters")
		}
	}
	c.mu.Lock()
	if s.EnrollmentToken == redacted { // the masked value sent back unchanged
		s.EnrollmentToken = c.settings.EnrollmentToken
	}
	c.settings = s
	c.mu.Unlock()
	c.poke()
	return nil
}

// Status is shown on the dashboard.
func (c *Client) Status() any {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := map[string]any{
		"enabled":        c.settings.Enabled,
		"enrolled":       c.cred != nil,
		"config_version": c.applied,
		"last_error":     c.lastErr,
	}
	if c.cred != nil {
		st["device_id"] = c.cred.DeviceID
	}
	if !c.lastOK.IsZero() {
		st["last_contact"] = c.lastOK
	}
	return st
}

func (c *Client) Fields() []config.Field {
	return []config.Field{
		{Key: "enabled", Label: "Managed by orchestrator", Type: "bool"},
		{Key: "url", Label: "Orchestrator URL", Type: "string", Help: "e.g. https://roomnode.<tailnet>.ts.net (turn on the Tailscale add-on first)"},
		{Key: "enrollment_token", Label: "Enrollment token", Type: "password", Help: "Only needed until the device is enrolled"},
		{Key: "ca_cert", Label: "CA certificate (PEM)", Type: "text", Help: "Optional: trust this CA instead of the system roots"},
		{Key: "pin_sha256", Label: "Certificate pin (SHA-256 of SPKI)", Type: "string", Help: "Optional: hex SHA-256 of the server certificate public key"},
	}
}

// ---- loop ----

func (c *Client) poke() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Run blocks until ctx is done, talking to the orchestrator while enabled.
func (c *Client) Run(ctx context.Context) {
	go c.commandLoop(ctx)
	go c.previewLoop(ctx)
	backoff := time.Duration(0)
	select { // settings applied before Run don't need an extra wake-up
	case <-c.wake:
	default:
	}
	for {
		wait := c.opts.Interval
		if c.snapshot().Enabled {
			next, err := c.Tick(ctx)
			c.mu.Lock()
			if err != nil {
				c.lastErr = err.Error()
			} else {
				c.lastErr = ""
				c.lastOK = time.Now()
			}
			c.mu.Unlock()
			if err != nil {
				if backoff == 0 {
					backoff = 2 * time.Second
				} else {
					backoff = min(backoff*2, c.opts.MaxBackoff)
				}
				wait = backoff
				c.log.Warn("orchestrator sync failed", "err", err, "retry_in", wait)
			} else {
				backoff = 0
				if next > 0 {
					wait = next
				}
			}
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-c.wake:
			t.Stop()
		case <-t.C:
		}
	}
}

func (c *Client) snapshot() Settings {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.settings
}

// errUnauthorized means the orchestrator no longer knows our credential.
var errUnauthorized = errors.New("fleet: credential rejected")

// Tick performs one sync: enroll if needed, heartbeat, pull config, run an
// update. It returns the server-suggested interval.
func (c *Client) Tick(ctx context.Context) (time.Duration, error) {
	s := c.snapshot()
	hc, err := httpClient(s)
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	cred := c.cred
	c.mu.Unlock()
	if cred == nil || cred.URL != s.URL {
		if cred, err = c.enroll(ctx, hc, s); err != nil {
			return 0, err
		}
	}
	var resp fleetapi.HeartbeatResponse
	err = c.call(ctx, hc, cred, "POST", "/api/v1/device/heartbeat", fleetapi.Heartbeat{Status: c.status(), AppliedConfigVersion: c.appliedVersion()}, &resp)
	if errors.Is(err, errUnauthorized) {
		c.forget()
		return 0, err
	}
	if err != nil {
		return 0, err
	}
	c.setFeatures(resp.Features)
	if c.hasFeature(fleetapi.FeatureSchema) {
		if err := c.reportSchema(ctx, hc, cred, resp.SchemaHash); err != nil {
			c.log.Warn("reporting settings schema failed", "err", err)
		}
	}
	if resp.ConfigVersion != "" && resp.ConfigVersion != c.appliedVersion() {
		if err := c.syncConfig(ctx, hc, cred); err != nil {
			return 0, err
		}
	}
	if resp.Update != nil {
		c.runUpdate(ctx, hc, cred, *resp.Update)
	}
	return time.Duration(resp.PollSeconds) * time.Second, nil
}

func (c *Client) appliedVersion() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.applied
}

func (c *Client) syncConfig(ctx context.Context, hc *http.Client, cred *Credential) error {
	var dc fleetapi.DesiredConfig
	if err := c.call(ctx, hc, cred, "GET", "/api/v1/device/config", nil, &dc); err != nil {
		return err
	}
	doc, err := stripFleet(dc.Config)
	report := fleetapi.ConfigApplied{Version: dc.Version}
	if err == nil && c.opts.Store != nil {
		err = c.opts.Store.Import(doc)
	} else if err == nil {
		err = errors.New("no config store wired")
	}
	if err != nil {
		report.Error = err.Error()
		c.log.Error("applying orchestrator config failed", "version", dc.Version, "err", err)
	} else {
		c.mu.Lock()
		c.applied = dc.Version
		c.mu.Unlock()
		c.log.Info("applied orchestrator config", "version", dc.Version)
	}
	if rerr := c.call(ctx, hc, cred, "POST", "/api/v1/device/config/applied", report, nil); rerr != nil {
		return rerr
	}
	if err != nil {
		return fmt.Errorf("apply config %s: %w", dc.Version, err)
	}
	return nil
}

// stripFleet drops the "fleet" section from a pushed document so the
// orchestrator cannot cut the device off by changing its own connection settings.
func stripFleet(raw json.RawMessage) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("desired config: %w", err)
	}
	delete(m, "fleet")
	return json.Marshal(m)
}

func (c *Client) runUpdate(ctx context.Context, hc *http.Client, cred *Credential, u fleetapi.Update) {
	c.log.Info("installing update", "version", u.Version, "bundle", u.BundleURL)
	err := c.opts.Updater.Install(ctx, u)
	res := fleetapi.UpdateResult{ReleaseID: u.ReleaseID, RolloutID: u.RolloutID, Success: err == nil}
	if err != nil {
		res.Error = err.Error()
		c.log.Error("update failed", "version", u.Version, "err", err)
	}
	if err := c.call(ctx, hc, cred, "POST", "/api/v1/device/update/result", res, nil); err != nil {
		c.log.Error("reporting update result failed", "err", err)
	}
}

func (c *Client) status() fleetapi.Status {
	host, _ := os.Hostname()
	st := fleetapi.Status{Hostname: host, Model: c.opts.Model, Arch: runtime.GOARCH, Version: c.opts.Version, IPs: c.opts.IPs()}
	if c.opts.CurrentSource != nil {
		st.CurrentSource = c.opts.CurrentSource()
	}
	if c.opts.Addons != nil {
		st.Addons = c.opts.Addons()
	}
	if c.opts.Screen != nil {
		sc := c.opts.Screen()
		st.Screen = &sc
	}
	if c.opts.ListSources != nil {
		st.Sources = c.opts.ListSources()
	}
	st.Capabilities = c.capabilities()
	return st
}

func (c *Client) enroll(ctx context.Context, hc *http.Client, s Settings) (*Credential, error) {
	if s.EnrollmentToken == "" {
		return nil, errors.New("fleet: not enrolled and no enrollment token set")
	}
	st := c.status()
	req := fleetapi.EnrollRequest{Token: s.EnrollmentToken, Hostname: st.Hostname, Model: st.Model, Arch: st.Arch, Version: st.Version}
	var resp fleetapi.EnrollResponse
	if err := c.call(ctx, hc, &Credential{URL: s.URL}, "POST", "/api/v1/enroll", req, &resp); err != nil {
		return nil, fmt.Errorf("enroll: %w", err)
	}
	cred := &Credential{URL: s.URL, DeviceID: resp.DeviceID, APIKey: resp.APIKey}
	if err := c.saveCred(cred); err != nil {
		return nil, fmt.Errorf("save credential: %w", err)
	}
	c.mu.Lock()
	c.cred = cred
	c.applied = ""
	c.schemaSent = ""
	c.mu.Unlock()
	c.log.Info("enrolled with orchestrator", "device_id", cred.DeviceID)
	return cred, nil
}

func (c *Client) forget() {
	c.mu.Lock()
	c.cred = nil
	c.features = nil
	c.schemaSent = ""
	c.mu.Unlock()
	if c.opts.CredentialPath != "" {
		os.Remove(c.opts.CredentialPath)
	}
	c.log.Warn("orchestrator rejected credential; will re-enroll")
}

func (c *Client) loadCred() (*Credential, error) {
	if c.opts.CredentialPath == "" {
		return nil, errors.New("no credential path")
	}
	b, err := os.ReadFile(c.opts.CredentialPath)
	if err != nil {
		return nil, err
	}
	var cr Credential
	if err := json.Unmarshal(b, &cr); err != nil || cr.APIKey == "" {
		return nil, errors.New("bad credential file")
	}
	return &cr, nil
}

func (c *Client) saveCred(cr *Credential) error {
	if c.opts.CredentialPath == "" {
		return nil // memory only
	}
	b, _ := json.Marshal(cr)
	if err := os.MkdirAll(filepath.Dir(c.opts.CredentialPath), 0o700); err != nil {
		return err
	}
	tmp := c.opts.CredentialPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.opts.CredentialPath)
}

func (c *Client) call(ctx context.Context, hc *http.Client, cred *Credential, method, path string, body, out any) error {
	if body == nil {
		return c.send(ctx, hc, cred, method, path, "", nil, out)
	}
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return c.send(ctx, hc, cred, method, path, "application/json", bytes.NewReader(b), out)
}

// send makes one request; a non-nil out is decoded from a JSON response.
func (c *Client) send(ctx context.Context, hc *http.Client, cred *Credential, method, path, ctype string, rd io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, cred.URL+path, rd)
	if err != nil {
		return err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if cred.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cred.APIKey)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized && cred.APIKey != "" {
		return errUnauthorized
	}
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(msg))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// httpClient builds a client honouring the CA bundle and SPKI pin.
func httpClient(s Settings) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if s.CACert != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(s.CACert)) {
			return nil, errors.New("fleet: bad ca_cert")
		}
		tc.RootCAs = pool
	}
	if s.PinSHA256 != "" {
		want, err := hex.DecodeString(strings.ReplaceAll(strings.ToLower(s.PinSHA256), ":", ""))
		if err != nil {
			return nil, err
		}
		// Chain verification still runs (with RootCAs); the pin is checked in addition.
		tc.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("fleet: no peer certificate")
			}
			got := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
			if !bytes.Equal(got[:], want) {
				return errors.New("fleet: server certificate does not match pin")
			}
			return nil
		}
	}
	tr.TLSClientConfig = tc
	return &http.Client{Transport: tr, Timeout: 60 * time.Second}, nil
}

func localIPs() []string {
	var out []string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			out = append(out, n.IP.String())
		}
	}
	return out
}

func probeModel() string {
	for _, p := range []string{"/sys/firmware/devicetree/base/model", "/sys/class/dmi/id/product_name"} {
		if b, err := os.ReadFile(p); err == nil {
			return strings.TrimSpace(strings.TrimRight(string(b), "\x00"))
		}
	}
	return ""
}
