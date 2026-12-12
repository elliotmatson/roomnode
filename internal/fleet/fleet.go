// Package fleet is the device side of the roomnode orchestrator: it enrolls
// with a token, heartbeats status, pulls the desired config document and
// applies it through a ConfigStore, and hands update instructions to an
// Updater. Its own settings are the config.Section named "fleet".
package fleet

import (
	"bytes"
	"context"
	"crypto/rand"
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

// AfterInstaller is an Updater that has something to do once a successful
// install has been reported to the orchestrator (RAUCUpdater reboots).
type AfterInstaller interface {
	AfterInstall()
}

// RAUCUpdater runs `rauc install -- <bundle-url>`. RAUC verifies the bundle
// signature itself. The new slot is active after the next reboot; Reboot, if
// set, is called by AfterInstall, once the result has been reported.
type RAUCUpdater struct {
	Path   string // default "rauc"
	Reboot func()
}

func (r RAUCUpdater) Install(ctx context.Context, u fleetapi.Update) error {
	b, err := url.Parse(u.BundleURL)
	if err != nil || b.Scheme != "https" || b.Host == "" {
		return fmt.Errorf("update bundle URL must be https://, got %q", u.BundleURL)
	}
	p := r.Path
	if p == "" {
		p = "rauc"
	}
	out, err := exec.CommandContext(ctx, p, "install", "--", u.BundleURL).CombinedOutput()
	if err != nil {
		return fmt.Errorf("rauc install: %v: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// AfterInstall reboots into the new slot.
func (r RAUCUpdater) AfterInstall() {
	if r.Reboot != nil {
		r.Reboot()
	}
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
	Presentation  func() *fleetapi.PresentationStatus
	Sound         func() *fleetapi.Sound

	// Remote control from the orchestrator (command channel). Any may be
	// nil; the device then reports it can't do that and the orchestrator
	// greys the button out.
	SelectSource func(name string) error
	// Control carries out a CmdPresentation (Previous, Pause, Play …).
	Control func(fleetapi.PresentationArgs) error
	// Identify shows the device's name on its display for d. It should
	// return once that is showing (it goes away by itself).
	Identify func(ctx context.Context, d time.Duration) error
	// Restart restarts roomnoded and Reboot reboots the device. Both are
	// called after the command has been acknowledged.
	Restart func() error
	Reboot  func() error
	// Snapshot returns a small JPEG of the screen for the orchestrator's
	// preview. It is called while someone is looking, on request, and every
	// few minutes to tell whether a monitor is connected (an error saying
	// "no screen connected" means none is).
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
	// nonce is sent with every enrollment attempt for nonceToken.
	nonce, nonceToken string
	applied           string // applied config version
	lastErr           string
	lastOK            time.Time
	wake              chan struct{}

	// stale is a credential the orchestrator rejected. Its file is kept
	// until a new enrollment succeeds, and it is tried again meanwhile.
	stale        *Credential
	unauthSince  time.Time // first of the current run of rejections
	unauthCount  int
	failedConfig string                     // config version that failed to apply; not pulled again
	managed      map[string]map[string]bool // keys the last applied config set
	configErr    string
	osVersion    string
	hasUpdater   bool
	screenState  string // fleetapi.DisplayOK / DisplayNone / "" unknown
	screenAt     time.Time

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
	_, noUpdates := opts.Updater.(NoUpdater)
	hasUpdater := opts.Updater != nil && !noUpdates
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
	c.hasUpdater = hasUpdater
	c.osVersion = imageVersion(osReleasePath)
	if c.osVersion == "" {
		c.osVersion = opts.Version
	}
	return c
}

// osReleasePath holds IMAGE_VERSION on image installs.
var osReleasePath = "/usr/lib/os-release"

func imageVersion(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "IMAGE_VERSION="); ok {
			return strings.Trim(v, `"'`)
		}
	}
	return ""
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
	if c.configErr != "" {
		st["config_error"] = c.configErr
	}
	if c.stale != nil {
		st["credential_rejected"] = true
		st["last_error"] = "The orchestrator no longer accepts this device. Enter a new enrollment token to enroll it again."
	}
	if strings.HasPrefix(c.settings.URL, "http://") {
		st["warning"] = "The orchestrator URL uses http://, so settings and the device key travel unencrypted. Use https:// (for example through Tailscale)."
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

// Poke sends a heartbeat now, for news the orchestrator should see at
// once (a room's problems changed).
func (c *Client) Poke() { c.poke() }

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
				c.mu.Lock()
				if time.Now().Before(c.watchUntil) {
					wait = min(wait, watchedBeat) // someone is looking: keep it fresh
				}
				c.mu.Unlock()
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

// errUnauthorized means the orchestrator itself said it doesn't know our
// credential (a 401 with its JSON error body, not a proxy's).
var errUnauthorized = errors.New("fleet: credential rejected")

// A credential is only dropped after the orchestrator has rejected it
// forgetCount times over at least forgetAfter, so a misconfigured proxy or
// a brief restore from backup doesn't orphan the fleet.
var (
	forgetAfter = 3 * time.Minute
	forgetCount = 3
)

// noteUnauthorized counts a rejection and reports whether to forget.
func (c *Client) noteUnauthorized() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.unauthCount == 0 {
		c.unauthSince = now
	}
	c.unauthCount++
	return c.unauthCount >= forgetCount && now.Sub(c.unauthSince) >= forgetAfter
}

// Tick performs one sync: enroll if needed, heartbeat, pull config, run an
// update. It returns the server-suggested interval.
func (c *Client) Tick(ctx context.Context) (time.Duration, error) {
	s := c.snapshot()
	hc, err := httpClient(s)
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	cred, stale := c.cred, c.stale
	c.mu.Unlock()
	usingStale := false
	if cred == nil || cred.URL != s.URL {
		ncred, err := c.enroll(ctx, hc, s)
		switch {
		case err == nil:
			cred = ncred
		case stale != nil && stale.URL == s.URL:
			// Can't enroll again (no token): keep trying the old key in
			// case the orchestrator comes back to it.
			cred, usingStale = stale, true
		default:
			return 0, err
		}
	}
	var resp fleetapi.HeartbeatResponse
	err = c.call(ctx, hc, cred, "POST", "/api/v1/device/heartbeat", fleetapi.Heartbeat{Status: c.status(), AppliedConfigVersion: c.appliedVersion()}, &resp)
	if errors.Is(err, errUnauthorized) {
		if usingStale {
			return 0, errors.New("fleet: the orchestrator no longer accepts this device; enter a new enrollment token")
		}
		if c.noteUnauthorized() {
			c.forget()
		}
		return 0, err
	}
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	c.unauthCount = 0
	if usingStale { // the orchestrator knows us again
		c.cred, c.stale = stale, nil
		c.log.Info("orchestrator accepts the device credential again")
	}
	c.mu.Unlock()
	c.setFeatures(resp.Features)
	if c.hasFeature(fleetapi.FeatureSchema) {
		if err := c.reportSchema(ctx, hc, cred, resp.SchemaHash); err != nil {
			c.log.Warn("reporting settings schema failed", "err", err)
		}
	}
	// A config the device can't apply is reported to the orchestrator and
	// not pulled again; it must not stop heartbeats or the update below
	// (which may be what makes the config applicable).
	if v := resp.ConfigVersion; v != "" && v != c.appliedVersion() && v != c.failedVersion() {
		if err := c.syncConfig(ctx, hc, cred); err != nil {
			c.log.Warn("orchestrator config not applied", "err", err)
		}
	}
	if resp.Update != nil {
		c.runUpdate(ctx, hc, cred, *resp.Update)
	}
	return time.Duration(resp.PollSeconds) * time.Second, nil
}

func (c *Client) failedVersion() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failedConfig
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
	managed := managedKeys(doc)
	if err == nil {
		doc, err = c.overlayCurrent(doc)
	}
	report := fleetapi.ConfigApplied{Version: dc.Version}
	if err == nil && c.opts.Store != nil {
		err = c.opts.Store.Import(doc)
	} else if err == nil {
		err = errors.New("no config store wired")
	}
	c.mu.Lock()
	if err != nil {
		report.Error = err.Error()
		c.failedConfig, c.configErr = dc.Version, fmt.Sprintf("Settings from the orchestrator (version %s) were not applied: %v", dc.Version, err)
		c.log.Error("applying orchestrator config failed", "version", dc.Version, "err", err)
	} else {
		c.applied, c.failedConfig, c.configErr = dc.Version, "", ""
		c.managed = managed
		c.log.Info("applied orchestrator config", "version", dc.Version)
	}
	c.mu.Unlock()
	if rerr := c.call(ctx, hc, cred, "POST", "/api/v1/device/config/applied", report, nil); rerr != nil {
		return rerr
	}
	if err != nil {
		return fmt.Errorf("apply config %s: %w", dc.Version, err)
	}
	return nil
}

// overlayCurrent lays each pushed section over the section's current
// settings, so a fleet layer that sets a few keys leaves the rest alone
// (some sections decode a partial document over their defaults). Secrets
// keep their stored value, as with set_section.
func (c *Client) overlayCurrent(raw json.RawMessage) (json.RawMessage, error) {
	if c.opts.Sections == nil {
		return raw, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("desired config: %w", err)
	}
	for _, sec := range c.opts.Sections.Sections() {
		pushed, ok := m[sec.Name()]
		if !ok {
			continue
		}
		if w, ok := sec.(interface{ PushedWhole() bool }); ok && w.PushedWhole() {
			continue // the orchestrator sends all of it
		}
		var vals map[string]any
		if json.Unmarshal(pushed, &vals) != nil || vals == nil {
			continue // not an object: hand it over as is
		}
		b, err := json.Marshal(mergeValues(sec, vals))
		if err != nil {
			return nil, err
		}
		m[sec.Name()] = b
	}
	return json.Marshal(m)
}

// stripFleet drops the "fleet" section from a pushed document so the
// orchestrator cannot cut the device off by changing its own connection settings.
// managedKeys lists, per section, the keys a desired config sets ("*":
// the whole section, when it isn't an object).
func managedKeys(raw json.RawMessage) map[string]map[string]bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	out := map[string]map[string]bool{}
	for sec, v := range m {
		keys := map[string]bool{}
		var vals map[string]json.RawMessage
		if json.Unmarshal(v, &vals) != nil || vals == nil {
			keys["*"] = true
		}
		for k := range vals {
			keys[k] = true
		}
		out[sec] = keys
	}
	return out
}

// Managed lists, per section, the keys the orchestrator's settings set on
// this device ("*": all of it). Empty when not enrolled.
func (c *Client) Managed() map[string]map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.managed
}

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
	if rerr := c.call(ctx, hc, cred, "POST", "/api/v1/device/update/result", res, nil); rerr != nil {
		c.log.Error("reporting update result failed", "err", rerr)
	}
	// Reboot (RAUC) only now that the orchestrator has the result.
	if a, ok := c.opts.Updater.(AfterInstaller); ok && err == nil {
		c.log.Info("update installed; restarting into it", "version", u.Version)
		a.AfterInstall()
	}
}

func (c *Client) status() fleetapi.Status {
	host, _ := os.Hostname()
	st := fleetapi.Status{Hostname: host, Model: c.opts.Model, Arch: runtime.GOARCH, Version: c.opts.Version, IPs: c.opts.IPs(),
		OSVersion: c.osVersion, Display: c.displayState()}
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
	if c.opts.Presentation != nil {
		st.Presentation = c.opts.Presentation()
	}
	if c.opts.Sound != nil {
		st.Sound = c.opts.Sound()
	}
	st.Capabilities = c.capabilities()
	return st
}

func (c *Client) enroll(ctx context.Context, hc *http.Client, s Settings) (*Credential, error) {
	if s.EnrollmentToken == "" {
		return nil, errors.New("fleet: not enrolled and no enrollment token set")
	}
	st := c.status()
	req := fleetapi.EnrollRequest{Token: s.EnrollmentToken, Hostname: st.Hostname, Model: st.Model, Arch: st.Arch, Version: st.Version,
		Nonce: c.enrollNonceFor(s.EnrollmentToken)}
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
	c.stale = nil
	c.unauthCount = 0
	c.applied, c.failedConfig, c.configErr = "", "", ""
	c.schemaSent = ""
	c.mu.Unlock()
	c.log.Info("enrolled with orchestrator", "device_id", cred.DeviceID)
	c.clearToken()
	return cred, nil
}

// enrollNonceFor returns the nonce used for every enrollment attempt with
// this token, so a retry after a lost response is recognised.
func (c *Client) enrollNonceFor(token string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nonceToken != token || c.nonce == "" {
		b := make([]byte, 24)
		_, _ = rand.Read(b)
		c.nonce, c.nonceToken = hex.EncodeToString(b), token
	}
	return c.nonce
}

// clearToken removes the enrollment token once it has been used, so a
// leaked settings file or backup can't enroll another device with it.
func (c *Client) clearToken() {
	c.mu.Lock()
	s := c.settings
	c.mu.Unlock()
	if s.EnrollmentToken == "" {
		return
	}
	s.EnrollmentToken = ""
	if c.opts.Sections != nil { // through the store, so it's saved
		raw, _ := json.Marshal(s)
		err := c.opts.Sections.Set(c.Name(), raw)
		if err == nil {
			return
		}
		c.log.Warn("clearing the used enrollment token failed", "err", err)
	}
	c.mu.Lock()
	c.settings.EnrollmentToken = ""
	c.mu.Unlock()
}

// forget stops using a credential the orchestrator keeps rejecting. Its
// file stays until a new enrollment replaces it, and it is still tried
// while no new enrollment is possible.
func (c *Client) forget() {
	c.mu.Lock()
	c.stale = c.cred
	c.cred = nil
	c.unauthCount = 0
	c.features = nil
	c.schemaSent = ""
	c.mu.Unlock()
	c.log.Warn("orchestrator keeps rejecting this device's credential; enrolling again if a token is set")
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

// ErrNotEnrolled is returned by Download before the device has enrolled.
var ErrNotEnrolled = errors.New("fleet: not enrolled with an orchestrator")

// Download writes a file from the orchestrator's content store to w, using
// this device's credential. Presentations fetch their media with it.
func (c *Client) Download(ctx context.Context, name string, w io.Writer) error {
	c.mu.Lock()
	cred := c.cred
	c.mu.Unlock()
	if cred == nil {
		return ErrNotEnrolled
	}
	hc, err := httpClient(c.snapshot())
	if err != nil {
		return err
	}
	// A video can take longer than the API's 60 s limit. Instead: the
	// orchestrator must answer within that, and the download fails only
	// when no data arrives for downloadStall.
	hc.Timeout = 0
	hc.Transport.(*http.Transport).ResponseHeaderTimeout = 60 * time.Second
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := time.AfterFunc(downloadStall, func() { cancel(errDownloadStalled) })
	defer stall.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cred.URL+"/content/"+url.PathEscape(name), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cred.APIKey)
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("GET /content/%s: %s: %s", name, resp.Status, bytes.TrimSpace(msg))
	}
	_, err = io.Copy(w, &stallReader{r: resp.Body, t: stall})
	if cause := context.Cause(ctx); errors.Is(cause, errDownloadStalled) {
		return cause
	}
	return err
}

// downloadStall is how long a download may go without receiving data.
var downloadStall = 2 * time.Minute

var errDownloadStalled = errors.New("fleet: download stalled")

// stallReader restarts the stall timer whenever data arrives.
type stallReader struct {
	r io.Reader
	t *time.Timer
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.t.Reset(downloadStall)
	}
	return n, err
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
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if orchestratorRejected(resp.Header.Get("Content-Type"), msg) {
			return errUnauthorized
		}
		return fmt.Errorf("%s %s: %s (not from the orchestrator; check the URL and any proxy): %s", method, path, resp.Status, bytes.TrimSpace(msg))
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

// orchestratorRejected tells the orchestrator's own credential rejection
// ({"error":"invalid device credential"}) from a proxy's 401.
func orchestratorRejected(ctype string, body []byte) bool {
	if !strings.HasPrefix(ctype, "application/json") {
		return false
	}
	var e struct {
		Error string `json:"error"`
	}
	return json.Unmarshal(body, &e) == nil && strings.Contains(strings.ToLower(e.Error), "credential")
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
