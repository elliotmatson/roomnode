// Package players runs the programs that put each source on screen
// (UxPlay, a Chromium kiosk, an NDI viewer) under supervision and reports
// their status.
package players

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/elliotmatson/roomnode/internal/sources"
)

// Status is a player's live state.
type Status struct {
	Running   bool `json:"running"`
	Connected bool `json:"connected"` // delivering video
	// NoSignal: the player has said its source has no picture (NDI), so
	// there's nothing to wait for before showing it.
	NoSignal bool `json:"no_signal,omitempty"`
	// Loading: a web page is still loading, so it isn't shown yet.
	Loading    bool   `json:"loading,omitempty"`
	Target     string `json:"target,omitempty"`
	Resolution string `json:"resolution,omitempty"`
	FrameRate  string `json:"frame_rate,omitempty"`
	PID        int    `json:"pid,omitempty"`
	Restarts   int    `json:"restarts"`
	Error      string `json:"error,omitempty"`
	// PIN is the AirPlay code a connecting phone must type, while it is
	// waiting for it.
	PIN string `json:"pin,omitempty"`
	// Client names the connected AirPlay device, e.g. "Anna's iPhone".
	Client string `json:"client,omitempty"`
	// Output is the player's last lines of output, for troubleshooting.
	Output []string `json:"output,omitempty"`
}

// outputLines is how many lines of player output are kept.
const outputLines = 40

// Player puts one kind of source on screen.
type Player interface {
	Kind() sources.Kind
	// AppID is the Wayland app_id the player's window is expected to have
	// ("" if unknown). Windows are also matched by Status().PID.
	AppID() string
	// Start runs the player for target (URL, NDI source name, ...). If it
	// is already running with the same target this is a no-op.
	Start(ctx context.Context, target string) error
	Stop()
	Status() Status
	// SetOnChange registers a callback for status changes.
	SetOnChange(func())
}

// WindowAware players are told when their window appears or disappears.
type WindowAware interface {
	WindowChanged(present bool)
}

// ErrNotConfigured is returned by Start when the player lacks settings.
var ErrNotConfigured = errors.New("player not configured")

// Common holds settings shared by all players.
type Common struct {
	Env     []string        // extra environment (WAYLAND_DISPLAY, XDG_RUNTIME_DIR, ...)
	EnvFunc func() []string // if set, called at each start; appended after Env
	Start   StartFunc
	Log     *slog.Logger
}

// proc is the shared supervised-process implementation.
type proc struct {
	kind  sources.Kind
	appID string
	sup   Supervisor
	build func(target string) (Cmd, error)
	line  func(string) // optional log parser

	mu       sync.Mutex
	target   string
	started  bool
	onChange func()
	out      []string // last outputLines lines
}

func newProc(kind sources.Kind, appID string, c Common) *proc {
	p := &proc{kind: kind, appID: appID}
	p.sup = Supervisor{Name: string(kind), Start: c.Start, Log: c.Log}
	p.sup.OnLine = func(l string) {
		p.mu.Lock()
		if len(p.out) >= outputLines {
			p.out = append(p.out[:0], p.out[1:]...)
		}
		if len(l) > 300 {
			l = l[:300]
		}
		p.out = append(p.out, l)
		p.mu.Unlock()
		if p.line != nil {
			p.line(l)
		}
	}
	p.sup.OnChange = p.changed
	return p
}

func (p *proc) Kind() sources.Kind { return p.kind }
func (p *proc) AppID() string      { return p.appID }

func (p *proc) SetOnChange(f func()) {
	p.mu.Lock()
	p.onChange = f
	p.mu.Unlock()
}

func (p *proc) changed() {
	p.mu.Lock()
	f := p.onChange
	p.mu.Unlock()
	if f != nil {
		f()
	}
}

func (p *proc) Start(ctx context.Context, target string) error {
	p.mu.Lock()
	if p.started && p.target == target && p.sup.Active() {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()
	cmd, err := p.build(target)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.target, p.started = target, true
	p.mu.Unlock()
	p.sup.Run(ctx, cmd)
	return nil
}

func (p *proc) Stop() {
	p.mu.Lock()
	p.started = false
	p.mu.Unlock()
	p.sup.Stop()
}

func (p *proc) baseStatus() Status {
	st := p.sup.State()
	p.mu.Lock()
	defer p.mu.Unlock()
	s := Status{Running: st.Running, PID: st.PID, Restarts: st.Restarts, Output: append([]string(nil), p.out...)}
	if p.started {
		s.Target = p.target
	}
	if st.Err != nil {
		s.Error = st.Err.Error()
	}
	return s
}

func (p *proc) Status() Status {
	s := p.baseStatus()
	s.Connected = s.Running
	return s
}

// ---- UxPlay ----

// UxPlayConfig configures the AirPlay receiver.
type UxPlayConfig struct {
	Binary     string // default "uxplay"
	Name       string // AirPlay name shown on phones
	Resolution string // "1920x1080", requested from the client
	FPS        int    // max frame rate
	// Access is who may connect, as display.Settings.AirPlayAccess: ""
	// anyone; "first" a random code shown on screen, once per phone (uxplay
	// -pin); "every" a random code on screen at every connection (uxplay
	// -pw); "fixed" PIN, once per phone (-pin nnnn); "password" Password
	// (-pw pwd). Only the random codes are shown on screen.
	Access   string
	PIN      string
	Password string
	// KeyFile keeps uxplay's private key (-key), so the receiver keeps the
	// same identity across restarts: a phone that paired with a code
	// otherwise doesn't recognise it and asks again.
	KeyFile string
	// Sink is the GStreamer video sink; default waylandsink.
	Sink      string
	ExtraArgs []string
	// Stdbuf, when set, is the stdbuf program uxplay is run under with
	// line-buffered output. uxplay logs with printf, which a pipe holds in
	// 4 KB blocks: without it the PIN prompt and the connect and
	// disconnect lines arrive late or not at all.
	Stdbuf string
}

// UxPlay is the AirPlay mirroring receiver. It is meant to run all the
// time so a phone can connect whenever it likes.
type UxPlay struct {
	*proc
	cfg UxPlayConfig

	smu     sync.Mutex
	logConn bool
	window  bool
	res     string
	pin     string
	pinGen  int
	pinAt   []time.Time // recent PIN prompts shown (rate limit)
	client  string
}

// PINTimeout is how long an AirPlay code stays on screen if the phone
// never finishes connecting.
var PINTimeout = 90 * time.Second

// NewUxPlay returns an AirPlay player.
func NewUxPlay(cfg UxPlayConfig, c Common) *UxPlay {
	u := &UxPlay{proc: newProc(sources.KindAirPlay, "", c), cfg: cfg}
	u.build = func(string) (Cmd, error) {
		bin := or(cfg.Binary, "uxplay")
		if cfg.Stdbuf != "" {
			// stdbuf execs uxplay, so the PID (used to find its window)
			// is uxplay's.
			return Cmd{Path: cfg.Stdbuf, Args: append([]string{"-oL", "-eL", bin}, u.Args()...), Env: c.env()}, nil
		}
		return Cmd{Path: bin, Args: u.Args(), Env: c.env()}, nil
	}
	u.line = u.parseLine
	u.sup.OnChange = func() {
		if !u.sup.State().Running {
			u.reset()
		}
		u.changed()
	}
	return u
}

// Args returns the uxplay command line.
func (u *UxPlay) Args() []string {
	a := []string{"-n", or(u.cfg.Name, "roomnode"), "-nh", "-vs", or(u.cfg.Sink, "waylandsink"), "-nohold"}
	if u.cfg.KeyFile != "" {
		a = append(a, "-key", u.cfg.KeyFile)
	}
	if u.cfg.Resolution != "" {
		a = append(a, "-s", u.cfg.Resolution)
	}
	if u.cfg.FPS > 0 {
		a = append(a, "-fps", strconv.Itoa(u.cfg.FPS))
	}
	switch u.cfg.Access {
	case "first":
		a = append(a, "-pin")
	case "every":
		a = append(a, "-pw")
	case "fixed":
		a = append(a, "-pin", u.cfg.PIN)
	case "password":
		a = append(a, "-pw", u.cfg.Password)
	}
	return append(a, u.cfg.ExtraArgs...)
}

var (
	uxConnect = []string{
		"connection request from", "client identified as",
		"begin streaming to gstreamer video pipeline",
		"accepted ipv4 client", "accepted ipv6 client",
	}
	uxDisconnect = []string{
		"connection closed", "lost connection with client", "open connections: 0",
	}
	uxOpenConns = regexp.MustCompile(`(?i)open connections:\s*([1-9]\d*)`)
	uxSize      = regexp.MustCompile(`width\s*=\s*(\d+)(?:\.\d+)?\s+height\s*=\s*(\d+)`)
	// uxplay 1.71: *** CLIENT MUST NOW ENTER PIN = "1234" AS AIRPLAY PASSWORD
	// Anchored to the whole line: a phone's name appears in other lines
	// and must not be able to fake a PIN prompt.
	uxPIN = regexp.MustCompile(`(?i)^\s*\**\s*client must now enter pin\s*=\s*"?(\d{4})"?(?:\s+as airplay password)?\s*$`)
	// uxplay 1.71: connection request from Anna's iPhone (iPhone15,2) with deviceID = ...
	uxClient  = regexp.MustCompile(`(?i)^\s*connection request from (.+?) \(([^)]*)\) with deviceid`)
	uxPINDone = []string{"pair-pin-setup success", "begin streaming to gstreamer video pipeline"}
)

// ParsePIN returns the code from a uxplay "enter PIN" line, or "".
func ParsePIN(line string) string {
	if m := uxPIN.FindStringSubmatch(line); m != nil {
		return m[1]
	}
	return ""
}

// parseLine updates connection state from one uxplay log line. The
// patterns are best-effort across uxplay versions; the sway window (which
// uxplay opens on stream start and closes on stop) is the second signal.
func (u *UxPlay) parseLine(line string) {
	l := strings.ToLower(line)
	changed := false
	u.smu.Lock()
	// A connection request line carries the phone's chosen name: take the
	// name and the connect from it and match nothing else in it.
	if m := uxClient.FindStringSubmatch(line); m != nil {
		if m[1] != u.client {
			u.client, changed = m[1], true
		}
		if !u.logConn {
			u.logConn, changed = true, true
		}
		u.smu.Unlock()
		if changed {
			u.changed()
		}
		return
	}
	// A fixed code is logged too, but it must not go on screen.
	if pin := ParsePIN(line); pin != "" && u.showsPIN() {
		if u.allowPIN() {
			u.pin, changed = pin, true
			u.pinGen++
			gen := u.pinGen
			time.AfterFunc(PINTimeout, func() { u.clearPIN(gen) })
		} else if u.pin != "" {
			// uxplay has made a new code, and the old one no longer
			// works: hide it rather than show a code that will fail.
			u.pin, changed = "", true
		}
	}
	for _, p := range uxPINDone {
		if strings.Contains(l, p) && u.pin != "" {
			u.pin, changed = "", true
		}
	}
	disc := false
	for _, p := range uxDisconnect {
		if strings.Contains(l, p) {
			disc = true
			if u.logConn || u.client != "" {
				u.logConn, u.res, u.client, changed = false, "", "", true
			}
		}
	}
	if !disc {
		for _, p := range uxConnect {
			if strings.Contains(l, p) && !u.logConn {
				u.logConn, changed = true, true
			}
		}
		if uxOpenConns.MatchString(line) && !u.logConn {
			u.logConn, changed = true, true
		}
	}
	if m := uxSize.FindAllStringSubmatch(line, -1); m != nil {
		last := m[len(m)-1]
		if r := last[1] + "x" + last[2]; r != u.res {
			u.res, changed = r, true
		}
	}
	u.smu.Unlock()
	if changed {
		u.changed()
	}
}

// WindowChanged implements WindowAware.
func (u *UxPlay) WindowChanged(present bool) {
	u.smu.Lock()
	changed := u.window != present
	u.window = present
	if !present {
		u.logConn = false // uxplay closes its window when mirroring stops
	}
	u.smu.Unlock()
	if changed {
		u.changed()
	}
}

// PIN prompts take over the screen, so anyone on the network could keep
// it on the code screen; at most maxPINs prompts per pinWindow are shown.
const (
	maxPINs   = 3
	pinWindow = time.Minute
)

// allowPIN records a PIN prompt and reports whether to show it. Caller
// holds smu.
// showsPIN reports whether the code uxplay asks for is shown on screen:
// only a random one, which proves the person can see the screen.
func (u *UxPlay) showsPIN() bool { return u.cfg.Access == "first" || u.cfg.Access == "every" }

func (u *UxPlay) allowPIN() bool {
	now := time.Now()
	kept := u.pinAt[:0]
	for _, t := range u.pinAt {
		if now.Sub(t) < pinWindow {
			kept = append(kept, t)
		}
	}
	u.pinAt = kept
	if len(kept) >= maxPINs {
		return false
	}
	u.pinAt = append(u.pinAt, now)
	return true
}

func (u *UxPlay) reset() {
	u.smu.Lock()
	u.logConn, u.window, u.res, u.pin, u.client = false, false, "", "", ""
	u.smu.Unlock()
}

func (u *UxPlay) clearPIN(gen int) {
	u.smu.Lock()
	changed := u.pinGen == gen && u.pin != ""
	if changed {
		u.pin = ""
	}
	u.smu.Unlock()
	if changed {
		u.changed()
	}
}

// Status implements Player.
func (u *UxPlay) Status() Status {
	s := u.baseStatus()
	u.smu.Lock()
	defer u.smu.Unlock()
	// While a phone is typing the code it is not mirroring yet.
	s.Connected = s.Running && (u.window || (u.logConn && u.pin == ""))
	if s.Running {
		s.PIN, s.Client = u.pin, u.client
	}
	if s.Connected {
		s.Resolution = u.res
		if u.cfg.FPS > 0 {
			s.FrameRate = strconv.Itoa(u.cfg.FPS)
		}
	}
	return s
}

// ---- Chromium kiosk ----

// ChromiumConfig configures a kiosk browser instance.
type ChromiumConfig struct {
	Binary     string // default "chromium"
	ProfileDir string // dedicated --user-data-dir
	AppID      string // passed as --class (Wayland app_id on recent Chromium)
	ExtraArgs  []string
	// ArgsFor, if set, adds arguments for the URL being opened (the Web
	// page's zoom, which the test pattern on the same player must not get).
	ArgsFor func(url string) []string
	// DevTools lets Reload reload the page (over --remote-debugging-pipe).
	DevTools bool
}

// Chromium shows a URL full screen.
type Chromium struct {
	*proc
	cfg ChromiumConfig
	dt  devtools

	// With DevTools, a page counts as loading (Status.Loading) from each
	// start until it has loaded, or for at most pageLoadWait.
	lmu     sync.Mutex
	loading bool
	gen     int
}

// pageLoadWait bounds how long a page may count as loading: a page that
// never finishes (a stuck request) is shown anyway.
var pageLoadWait = 15 * time.Second

// Start implements Player. With DevTools, it then watches the page load.
func (c *Chromium) Start(ctx context.Context, target string) error {
	if st := c.proc.Status(); st.Running && st.Target == target {
		return c.proc.Start(ctx, target)
	}
	if err := c.proc.Start(ctx, target); err != nil {
		return err
	}
	if c.cfg.DevTools {
		c.lmu.Lock()
		c.gen++
		gen := c.gen
		c.loading = true
		c.lmu.Unlock()
		go c.watchLoad(ctx, gen)
	}
	return nil
}

// watchLoad asks the browser every quarter second whether the page has
// loaded, and reports when it has (or after pageLoadWait).
func (c *Chromium) watchLoad(ctx context.Context, gen int) {
	deadline := time.Now().Add(pageLoadWait)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		time.Sleep(250 * time.Millisecond)
		c.lmu.Lock()
		stale := c.gen != gen
		c.lmu.Unlock()
		if stale {
			return
		}
		if ok, err := c.dt.loaded(); err == nil && ok {
			break
		}
	}
	c.lmu.Lock()
	done := c.gen == gen && c.loading
	if done {
		c.loading = false
	}
	c.lmu.Unlock()
	if done {
		c.changed()
	}
}

// Status implements Player.
func (c *Chromium) Status() Status {
	s := c.proc.Status()
	c.lmu.Lock()
	s.Loading = s.Running && c.loading
	c.lmu.Unlock()
	return s
}

// Reload reloads the page being shown, without restarting the browser.
// It needs ChromiumConfig.DevTools.
func (c *Chromium) Reload() error {
	if !c.cfg.DevTools {
		return errors.New("chromium: started without DevTools")
	}
	return c.dt.reload()
}

// NewChromium returns a kiosk browser player for kind (web, idle, presentation).
// Its target is the URL to show.
func NewChromium(kind sources.Kind, cfg ChromiumConfig, c Common) *Chromium {
	ch := &Chromium{proc: newProc(kind, cfg.AppID, c), cfg: cfg}
	ch.build = func(url string) (Cmd, error) {
		if url == "" {
			return Cmd{}, fmt.Errorf("%s: no URL configured: %w", kind, ErrNotConfigured)
		}
		cmd := Cmd{Path: or(cfg.Binary, "chromium"), Args: ch.Args(url), Env: c.env(),
			Before: func() { clearProfileLock(cfg.ProfileDir) }}
		if cfg.DevTools {
			cmd.Files = ch.dt.files
		}
		return cmd, nil
	}
	return ch
}

// clearProfileLock removes Chromium's profile lock. Each profile belongs
// to one player, which stops its Chromium before starting another, so a
// lock left behind is always stale. Chromium refuses a lock naming another
// host name, as it does after a reboot that renamed the device, and would
// otherwise never start again.
func clearProfileLock(dir string) {
	if dir == "" {
		return
	}
	for _, f := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
		_ = os.Remove(filepath.Join(dir, f))
	}
}

// Args returns the chromium command line for url.
func (c *Chromium) Args(url string) []string {
	a := []string{
		"--ozone-platform=wayland",
		"--enable-features=UseOzonePlatform",
		"--kiosk",
		"--no-first-run",
		"--noerrdialogs",
		"--disable-infobars",
		"--disable-session-crashed-bubble",
		"--disable-features=Translate",
		"--disable-component-update",
		"--check-for-update-interval=31536000",
		"--password-store=basic",
		"--autoplay-policy=no-user-gesture-required",
	}
	if c.cfg.ProfileDir != "" {
		a = append(a, "--user-data-dir="+c.cfg.ProfileDir)
	}
	if c.cfg.DevTools {
		a = append(a, "--remote-debugging-pipe")
	}
	if c.cfg.AppID != "" {
		a = append(a, "--class="+c.cfg.AppID)
	}
	a = append(a, c.cfg.ExtraArgs...)
	if c.cfg.ArgsFor != nil {
		a = append(a, c.cfg.ArgsFor(url)...)
	}
	return append(a, url)
}

// ---- NDI ----

// NDIConfig configures an external NDI viewer. Command is a command line
// in which {source} is replaced by the NDI source name, e.g.
//
//	/usr/lib/roomnode/ndi-view --source {source}
type NDIConfig struct {
	Command string
	AppID   string
	// Sink is passed to roomnode-ndi-view as --sink (video sink).
	Sink string
}

// NDI runs an external NDI viewer. The NDI runtime and viewer come from the
// NDI add-on; without a configured command Start returns ErrNotConfigured.
// Connected means the viewer reports video (roomnode-ndi-view prints
// "roomnode-ndi: video WxH N/D" and "roomnode-ndi: no video"). A viewer
// that prints no such lines counts as connected while it runs.
type NDI struct {
	*proc

	smu      sync.Mutex
	reported bool // the viewer has printed a status line
	video    bool
	res, fps string
}

var ndiVideoLine = regexp.MustCompile(`^roomnode-ndi: video (\d+)x(\d+) (\d+)/(\d+)\s*$`)

func (n *NDI) parseLine(line string) {
	n.smu.Lock()
	changed := false
	if m := ndiVideoLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
		fps := ""
		if num, _ := strconv.Atoi(m[3]); num > 0 {
			if den, _ := strconv.Atoi(m[4]); den > 0 {
				fps = strconv.FormatFloat(float64(num)/float64(den), 'f', -1, 64)
				if f, err := strconv.ParseFloat(fps, 64); err == nil && f != float64(int(f)) {
					fps = strconv.FormatFloat(f, 'f', 2, 64)
				}
			}
		}
		res := m[1] + "x" + m[2]
		changed = !n.video || n.res != res || n.fps != fps || !n.reported
		n.reported, n.video, n.res, n.fps = true, true, res, fps
	} else if strings.TrimSpace(line) == "roomnode-ndi: no video" {
		changed = n.video || !n.reported
		n.reported, n.video, n.res, n.fps = true, false, "", ""
	}
	n.smu.Unlock()
	if changed {
		n.changed()
	}
}

// Status implements Player.
func (n *NDI) Status() Status {
	s := n.baseStatus()
	n.smu.Lock()
	defer n.smu.Unlock()
	s.Connected = s.Running && (!n.reported || n.video)
	s.NoSignal = s.Running && n.reported && !n.video
	if s.Running && n.video {
		s.Resolution, s.FrameRate = n.res, n.fps
	}
	return s
}

// NewNDI returns an NDI player.
func NewNDI(cfg NDIConfig, c Common) *NDI {
	n := &NDI{proc: newProc(sources.KindNDI, cfg.AppID, c)}
	n.line = n.parseLine
	n.sup.OnChange = func() {
		if !n.sup.State().Running {
			n.smu.Lock()
			n.reported, n.video, n.res, n.fps = false, false, "", ""
			n.smu.Unlock()
		}
		n.changed()
	}
	n.build = func(src string) (Cmd, error) {
		if strings.TrimSpace(cfg.Command) == "" {
			return Cmd{}, fmt.Errorf("NDI viewer command not set (display.ndi_viewer_cmd; install the NDI add-on): %w", ErrNotConfigured)
		}
		if !sources.ValidNDIName(src) {
			return Cmd{}, fmt.Errorf("NDI source name %q can't be used", src)
		}
		f, err := SplitCommand(cfg.Command)
		if err != nil {
			return Cmd{}, err
		}
		for i := range f {
			f[i] = strings.ReplaceAll(f[i], "{source}", src)
		}
		if cfg.Sink != "" && filepath.Base(f[0]) == "roomnode-ndi-view" {
			f = append(f, "--sink", cfg.Sink)
		}
		return Cmd{Path: f[0], Args: f[1:], Env: c.env()}, nil
	}
	return n
}

// SplitCommand splits a command line on spaces, honouring '...' and "..."
// quoting and backslash escapes. No other shell syntax is interpreted.
func SplitCommand(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	in := false
	var q rune
	esc := false
	for _, r := range s {
		switch {
		case esc:
			cur.WriteRune(r)
			esc, in = false, true
		case r == '\\' && q != '\'':
			esc = true
		case q != 0:
			if r == q {
				q = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			q, in = r, true
		case unicode.IsSpace(r):
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if q != 0 || esc {
		return nil, fmt.Errorf("unterminated quote or escape in %q", s)
	}
	if in {
		out = append(out, cur.String())
	}
	if len(out) == 0 {
		return nil, errors.New("empty command")
	}
	return out, nil
}

func (c Common) env() []string {
	e := append([]string(nil), c.Env...)
	if c.EnvFunc != nil {
		e = append(e, c.EnvFunc()...)
	}
	return e
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
