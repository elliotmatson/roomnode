package display

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/audio"
	"github.com/elliotmatson/roomnode/internal/players"
	"github.com/elliotmatson/roomnode/internal/sources"
	"github.com/elliotmatson/roomnode/internal/sway"
)

// Sink receives status from the Manager and supplies the source list.
// *sources.Manager implements it.
type Sink interface {
	UpdateStatus(connected bool, res, fps string)
	Status() sources.Status
	List() []sources.Source
}

// PlayerFactory builds the player for a kind from settings. Tests inject
// fakes; DefaultPlayers builds the real ones.
type PlayerFactory func(kind sources.Kind, s Settings) players.Player

// Options configure a Manager. Zero values are filled with defaults.
// NDIViewerFile holds the NDI viewer command line when Options doesn't. It
// is in /etc (root-owned, from the image), not in network-settable config.
const NDIViewerFile = "/etc/roomnode/ndi-viewer"

type Options struct {
	Compositor Compositor    // default: &Sway{RuntimeDir: RuntimeDir}
	Players    PlayerFactory // default: m.DefaultPlayers
	RuntimeDir string        // Wayland session dir, default $XDG_RUNTIME_DIR or /run/user/<uid>
	StateDir   string        // browser profiles live here; default /var/lib/roomnode
	PagesAddr  string        // local pages listener; default 127.0.0.1:6791
	// Programs run for the players. They are options, not settings, so the
	// network-reachable dashboard can't choose what runs.
	ChromiumPath string // default "chromium"
	UxPlayPath   string // default "uxplay"
	// NDIViewerCmd is the NDI viewer command line ({source} is replaced);
	// default: the first line of /etc/roomnode/ndi-viewer, if it exists.
	NDIViewerCmd string
	// ParentPID returns a process's parent PID (default: from /proc), to
	// find windows that belong to a player's child process.
	ParentPID func(pid int) int
	// Timezone returns the IANA time zone the idle clock shows ("" for
	// the system's). Calendar returns upcoming events for the idle screen.
	Timezone func() string
	Calendar func() []IdleEvent
	// Pictures lists the uploaded pictures (paths) of a media area:
	// "logos" or "backgrounds".
	Pictures func(area string) []string
	// Presentation is the assigned presentation, if the device has one
	// (see internal/presentation).
	Presentation Presentation
	// Audio chooses the sound output and volume (internal/audio).
	Audio Audio
	Log   *slog.Logger
	Now   func() time.Time
}

// Audio is where the display settings' sound output and volume go.
type Audio interface {
	Set(key string, volume int)
	Outputs() []audio.Output
	Status() audio.Status
}

// Manager drives the screen. It implements sources.Switcher (Show,
// Restart) and config.Section/config.Schema ("display").
//
// What is shown is decided by the priority rules (rules.go) from the
// operator's selection and live signals; AirPlay (when enabled) and the
// Idle page are kept running in the background so switches to them are
// instant and phones can connect at any time. Other players run only while
// shown. Each kind's window lives on its own sway workspace "rn-<kind>",
// full screen; switching sources switches workspace.
type Manager struct {
	opt  Options
	comp Compositor
	log  *slog.Logger

	mu         sync.Mutex
	ctx        context.Context
	started    bool
	set        Settings
	rules      []Rule
	players    map[sources.Kind]players.Player
	playing    map[sources.Kind]string // source name each player is showing
	selected   sources.Source
	selectedAt time.Time
	shown      sources.Source
	decision   Decision
	signals    map[string]Signal
	placed     map[int64]bool
	// seenAt is when each kind's window was first seen (full screen).
	seenAt map[sources.Kind]time.Time
	// waitFor is the source the screen is to switch to once it's ready,
	// since waitSince.
	waitFor   string
	waitSince time.Time
	// winIDs are each kind's windows, as last seen; onScreen is the kind
	// whose workspace was last put on screen.
	winIDs   map[sources.Kind][]int64
	onScreen sources.Kind
	outputs  []sway.Output
	lastErr  error
	recheck  *time.Timer

	sinkMu sync.Mutex
	sink   Sink
	known  []sources.Source // cached sink.List(); see knownSources

	outputApplied bool

	setupMu    sync.Mutex
	setupCheck func() bool
	setupCode  func() string
	setupPort  int

	// identifyUntil: the idle screen shows the device's name and address
	// until then (Identify). identifySeen is closed when the idle page
	// first fetches its info with identify on.
	identifyUntil time.Time
	identifySeen  chan struct{}
	// pairCode is shown on the idle screen until pairUntil, with a QR
	// code of pairURL (Pair a phone).
	pairCode, pairURL string
	pairUntil         time.Time
	// pairRoom, when set, makes the code one for pairing with that nearby
	// room instead of a phone.
	pairRoom string

	// notice, when set, is shown full screen on the idle screen (a
	// software update in progress, say).
	notice *Notice

	kick       chan struct{}
	statusKick chan struct{}
}

// New returns a Manager with default settings. Call Attach, then Start.
func New(opt Options) *Manager {
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.ParentPID == nil {
		opt.ParentPID = procParentPID
	}
	if opt.StateDir == "" {
		opt.StateDir = "/var/lib/roomnode"
	}
	if opt.PagesAddr == "" {
		opt.PagesAddr = "127.0.0.1:6791"
	}
	if opt.RuntimeDir == "" {
		opt.RuntimeDir = defaultRuntimeDir()
	}
	if opt.Compositor == nil {
		opt.Compositor = &Sway{RuntimeDir: opt.RuntimeDir, Log: opt.Log}
	}
	if opt.ChromiumPath == "" {
		opt.ChromiumPath = "chromium"
	}
	if opt.UxPlayPath == "" {
		opt.UxPlayPath = "uxplay"
	}
	if opt.NDIViewerCmd == "" {
		if b, err := os.ReadFile(NDIViewerFile); err == nil {
			opt.NDIViewerCmd = strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0])
		}
	}
	m := &Manager{
		opt:        opt,
		comp:       opt.Compositor,
		log:        opt.Log.With("component", "display"),
		set:        DefaultSettings(),
		playing:    map[sources.Kind]string{},
		signals:    map[string]Signal{},
		placed:     map[int64]bool{},
		seenAt:     map[sources.Kind]time.Time{},
		selected:   sources.Source{Name: "Idle", Kind: sources.KindIdle},
		kick:       make(chan struct{}, 1),
		statusKick: make(chan struct{}, 1),
	}
	if m.opt.Players == nil {
		m.opt.Players = m.DefaultPlayers
	}
	m.rules = rulesFor(m.set)
	m.selectedAt = opt.Now()
	return m
}

// Attach connects the Manager to the source manager for status reporting
// and the source list.
func (m *Manager) Attach(s Sink) {
	list := s.List()
	m.sinkMu.Lock()
	m.sink, m.known = s, list
	m.sinkMu.Unlock()
	m.nudgeStatus()
}

// Start serves the local pages, starts the background players and begins
// reacting to sway and player events. It returns once the pages listener
// is up; everything else runs until ctx is done.
func (m *Manager) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", m.opt.PagesAddr)
	if err != nil {
		return fmt.Errorf("display pages: %w", err)
	}
	srv := &http.Server{Handler: m.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ln)
	go func() { <-ctx.Done(); srv.Close() }()

	m.mu.Lock()
	m.opt.PagesAddr = ln.Addr().String() // resolves ":0" in tests
	m.ctx = ctx
	m.started = true
	m.buildPlayers()
	m.mu.Unlock()

	go m.comp.Watch(ctx, m.nudge)
	go m.loop(ctx)
	go m.statusLoop(ctx)
	go m.refreshLoop(ctx)
	m.nudge()
	return nil
}

// ---- sources.Switcher ----

// Show implements sources.Switcher. It records the selection and applies
// the rules; it returns an error (and keeps the previous selection) if the
// player needed cannot start, e.g. NDI with no viewer configured.
func (m *Manager) Show(src sources.Source) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !validKind(src.Kind) {
		return fmt.Errorf("display: unknown source kind %q", src.Kind)
	}
	prev, prevAt := m.selected, m.selectedAt
	m.selected, m.selectedAt = src, m.opt.Now()
	if !m.started {
		return nil
	}
	if err := m.reconcile(); err != nil {
		m.selected, m.selectedAt = prev, prevAt
		if err2 := m.reconcile(); err2 != nil {
			m.log.Error("restoring previous source failed", "err", err2)
		}
		return err
	}
	return nil
}

// Restart implements sources.Switcher: it restarts every player.
func (m *Manager) Restart() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started {
		return errors.New("display: not started")
	}
	m.stopPlayers()
	m.buildPlayers()
	return m.reconcile()
}

// HostnameChanged rebuilds the AirPlay receiver when it is named after the
// device, so phones see the new name.
func (m *Manager) HostnameChanged() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started || m.set.AirPlayName != "" {
		return
	}
	m.rebuildPlayer(sources.KindAirPlay)
	if err := m.reconcile(); err != nil {
		m.log.Warn("reconcile after name change", "err", err)
	}
}

// ---- event handling ----

func (m *Manager) nudge() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

func (m *Manager) nudgeStatus() {
	select {
	case m.statusKick <- struct{}{}:
	default:
	}
}

func (m *Manager) loop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			m.mu.Lock()
			m.stopPlayers()
			m.started = false
			m.mu.Unlock()
			return
		case <-m.kick:
			m.mu.Lock()
			if err := m.reconcile(); err != nil {
				m.log.Warn("reconcile", "err", err)
			}
			m.mu.Unlock()
		}
	}
}

// ---- core ----

func validKind(k sources.Kind) bool {
	for _, x := range kinds {
		if x == k {
			return true
		}
	}
	return false
}

func (m *Manager) alwaysOn(k sources.Kind) bool {
	return k == sources.KindIdle || (k == sources.KindAirPlay && m.set.AirPlayEnabled)
}

func (m *Manager) buildPlayers() {
	m.players = map[sources.Kind]players.Player{}
	m.playing = map[sources.Kind]string{}
	for _, k := range kinds {
		p := m.opt.Players(k, m.set)
		if p == nil {
			continue
		}
		p.SetOnChange(func() { m.nudge(); m.nudgeStatus() })
		m.players[k] = p
	}
	m.placed = map[int64]bool{}
}

// playerKey is what a kind's player is built from (see DefaultPlayers):
// a player is rebuilt when its key changes.
func playerKey(k sources.Kind, s Settings) any {
	switch k {
	case sources.KindNDI:
		return s.VideoSink
	case sources.KindWeb:
		return s.WebZoom
	case sources.KindAirPlay:
		return [8]any{s.AirPlayEnabled, s.AirPlayName, s.Resolution, s.AirPlayFPS, s.AirPlayAccess, s.AirPlayPIN, s.AirPlayPassword, s.VideoSink}
	}
	return nil
}

// rebuildPlayer stops one kind's player and builds it again from the
// current settings. Caller holds m.mu.
func (m *Manager) rebuildPlayer(k sources.Kind) {
	if p := m.players[k]; p != nil {
		p.Stop()
	}
	delete(m.players, k)
	delete(m.playing, k)
	p := m.opt.Players(k, m.set)
	if p == nil {
		return
	}
	p.SetOnChange(func() { m.nudge(); m.nudgeStatus() })
	m.players[k] = p
}

func (m *Manager) stopPlayers() {
	for _, p := range m.players {
		p.Stop()
	}
}

// builtin local sources, as registered by sources.NewManager.
var builtin = map[string]sources.Source{
	"Idle":                    {Name: "Idle", Kind: sources.KindIdle},
	"AirPlay":                 {Name: "AirPlay", Kind: sources.KindAirPlay},
	"Web":                     {Name: "Web", Kind: sources.KindWeb},
	sources.TestPattern.Name:  sources.TestPattern,
	sources.Presentation.Name: sources.Presentation,
}

func (m *Manager) lookup(name string) (sources.Source, bool) {
	name = sources.Canonical(name)
	if name == m.selected.Name {
		return m.selected, true
	}
	if s, ok := builtin[name]; ok {
		return s, true
	}
	for _, s := range m.knownSources() {
		if s.Name == name {
			return s, true
		}
	}
	return sources.Source{}, false
}

func (m *Manager) listSources() []sources.Source {
	m.sinkMu.Lock()
	sink := m.sink
	m.sinkMu.Unlock()
	if sink == nil {
		out := make([]sources.Source, 0, len(builtin))
		for _, s := range builtin {
			out = append(out, s)
		}
		return out
	}
	return sink.List()
}

// knownSources returns the source list cached by statusLoop. reconcile
// must not call sink.List directly: Show runs while sources.Manager holds
// its write lock, so a read lock there would deadlock.
func (m *Manager) knownSources() []sources.Source {
	m.sinkMu.Lock()
	defer m.sinkMu.Unlock()
	return m.known
}

func (m *Manager) target(src sources.Source) string {
	base := "http://" + m.opt.PagesAddr
	switch src.Kind {
	case sources.KindWeb:
		if src.Target == sources.TestPatternTarget {
			return base + "/test/"
		}
		if src.Target != "" {
			return src.Target
		}
		return m.set.WebURL
	case sources.KindPresentation:
		return base + "/presentation/"
	case sources.KindIdle:
		return base + "/idle/"
	case sources.KindNDI:
		if src.Target != "" {
			return src.Target
		}
		return src.Name
	}
	return ""
}

func (m *Manager) startPlayer(src sources.Source) error {
	p := m.players[src.Kind]
	if p == nil {
		return fmt.Errorf("display: no player for %s", src.Kind)
	}
	if err := p.Start(m.ctx, m.target(src)); err != nil {
		m.lastErr = err
		return fmt.Errorf("display: %s: %w", src.Name, err)
	}
	m.playing[src.Kind] = src.Name
	return nil
}

// updateSignals refreshes live signals from player status.
func (m *Manager) updateSignals(now time.Time) {
	live := map[string]bool{}
	for k, p := range m.players {
		name := m.playing[k]
		if name == "" {
			continue
		}
		if st := p.Status(); st.Connected {
			live[name] = true
		}
	}
	for name := range live {
		if s := m.signals[name]; !s.Connected {
			m.signals[name] = Signal{Connected: true, Since: now}
		}
	}
	for name, s := range m.signals {
		if s.Connected && !live[name] {
			m.signals[name] = Signal{Connected: false, Since: now}
		}
	}
}

// reconcile makes the screen match the rules. Caller holds m.mu.
func (m *Manager) reconcile() error {
	if !m.started {
		return nil
	}
	now := m.opt.Now()

	// Background players first, so AirPlay can be detected at any time.
	for k, p := range m.players {
		if !m.alwaysOn(k) {
			continue
		}
		src := builtin[map[sources.Kind]string{sources.KindIdle: "Idle", sources.KindAirPlay: "AirPlay"}[k]]
		if err := p.Start(m.ctx, m.target(src)); err != nil {
			m.log.Error("background player failed", "kind", k, "err", err)
		}
		m.playing[k] = src.Name
	}
	// The selected source's player always runs, even while a rule shows
	// something else: a lost NDI signal can come back, and Web doesn't
	// reload after an AirPlay session ends. A presentation runs the
	// player of the slide on screen now.
	sel, slideLeft := m.resolve(m.selected, now)
	if err := m.startPlayer(sel); err != nil {
		return err
	}
	m.updateSignals(now)

	d := Decide(Input{Mode: ModeAuto, Selected: m.selected, SelectedAt: m.selectedAt, Now: now, Live: m.signals, Rules: m.rules})
	// Identify: show the idle screen, which shows the name and address
	// large, until the time is up.
	if until := m.identifyUntil; now.Before(until) {
		left := until.Sub(now)
		if d.Recheck > 0 && d.Recheck < left {
			left = d.Recheck
		}
		d = Decision{Show: "Idle", Rule: -1, Reason: "showing this device's name (Identify)", Recheck: left}
	}
	// Pair a phone: the idle screen shows the code until it's used or
	// runs out.
	if until := m.pairUntil; m.pairCode != "" && now.Before(until) {
		left := until.Sub(now)
		if d.Recheck > 0 && d.Recheck < left {
			left = d.Recheck
		}
		why := "showing a code to pair a phone"
		if m.pairRoom != "" {
			why = "showing a code to pair with " + m.pairRoom
		}
		d = Decision{Show: "Idle", Rule: -1, Reason: why, Recheck: left}
	}
	// A notice (an update in progress) takes the idle screen; an AirPlay
	// code, below, still goes above it.
	if m.notice != nil {
		d = Decision{Show: "Idle", Rule: -1, Reason: "showing: " + m.notice.Title, Recheck: d.Recheck}
	}
	// A phone asking for the AirPlay code: show it on the idle screen
	// (which displays it large) until the phone connects or gives up.
	if ap := m.players[sources.KindAirPlay]; ap != nil {
		if st := ap.Status(); st.PIN != "" {
			d = Decision{Show: "Idle", Rule: -1, Reason: "showing the AirPlay code", Recheck: d.Recheck}
		}
	}
	src, ok := m.lookup(d.Show)
	if !ok {
		m.log.Warn("rule names an unknown source; showing selection", "source", d.Show, "rule", d.Reason)
		src, d = m.selected, Decision{Show: m.selected.Name, Rule: -1, Reason: "rule target unknown: " + d.Show}
	}
	if src.Kind == sources.KindPresentation {
		src = sel
		if slideLeft > 0 && (d.Recheck == 0 || slideLeft < d.Recheck) {
			d.Recheck = slideLeft
		}
	}
	if src.Kind != sel.Kind {
		if err := m.startPlayer(src); err != nil {
			m.log.Error("rule target cannot start; showing selection", "source", src.Name, "err", err)
			src, d = m.selected, Decision{Show: m.selected.Name, Rule: -1, Reason: "rule target failed: " + err.Error()}
		}
	}
	present, placeCmds, swayUp := m.placeWindows(now)
	show, wait := src, time.Duration(0)
	if swayUp {
		show, wait = m.pickShown(src, present, now)
	}
	if !sameSource(show, src) {
		d = Decision{Show: show.Name, Rule: -1, Reason: "waiting for " + src.Name + " to have a picture", Recheck: d.Recheck}
		if d.Recheck == 0 || wait < d.Recheck {
			d.Recheck = wait
		}
	}
	if !sameSource(show, m.shown) || d.Reason != m.decision.Reason {
		m.log.Info("showing", "source", show.Name, "selected", m.selected.Name, "why", d.Reason)
	}
	m.shown, m.decision, m.lastErr = show, d, nil

	if m.recheck != nil {
		m.recheck.Stop()
		m.recheck = nil
	}
	if d.Recheck > 0 {
		m.recheck = time.AfterFunc(d.Recheck+10*time.Millisecond, m.nudge)
	}
	if swayUp {
		m.switchTo(m.shown.Kind, placeCmds)
	}
	// Players no longer needed stop after the switch, so the window going
	// away can fade out first.
	for k, other := range m.players {
		// A presentation's own page stays up between its other slides.
		keep := k == sources.KindPresentation && m.selected.Kind == sources.KindPresentation
		if k != src.Kind && k != show.Kind && k != sel.Kind && !keep && !m.alwaysOn(k) {
			other.Stop()
			delete(m.playing, k)
		}
	}
	m.nudgeStatus()
	return nil
}

// switchTo runs the window placement commands and puts kind k's workspace
// on screen. Caller holds m.mu.
func (m *Manager) switchTo(k sources.Kind, placeCmds []string) {
	// Full screen again on every switch: a kiosk browser that has left
	// full screen shows its tabs and address bar. sway ignores it for a
	// window already full screen.
	cmds := append(placeCmds, m.fullscreen(k)...)
	cmds = append(cmds, "workspace "+workspace(k))
	if err := m.comp.Run(strings.Join(cmds, "; ")); err != nil {
		m.log.Warn("sway layout", "err", err)
	}
	m.onScreen = k
}

// fullscreen returns the sway commands making kind k's windows full screen.
func (m *Manager) fullscreen(k sources.Kind) []string {
	var cmds []string
	for _, id := range m.winIDs[k] {
		cmds = append(cmds, fmt.Sprintf("[con_id=%d] fullscreen enable", id))
	}
	return cmds
}

// settleTime is how long a new window is kept off screen after it has
// been made full screen: a video sink may draw its first frames at the
// window's first size (in a corner) until its next frame. switchTimeout
// is the longest the screen waits for a new source to be ready. Tests
// shorten them.
var (
	settleTime    = 700 * time.Millisecond
	switchTimeout = 10 * time.Second
)

// pickShown returns what to put on screen when the rules say src: src once
// its player is ready (its window is up and settled, or it has said it
// has no picture), else what is on screen now, and when to look again.
// Waiting is skipped when nothing is on screen or what is has gone away.
// Caller holds m.mu.
func (m *Manager) pickShown(src sources.Source, present map[sources.Kind]bool, now time.Time) (sources.Source, time.Duration) {
	cur := m.shown
	if src.Kind == cur.Kind || cur.Name == "" || !present[cur.Kind] {
		m.waitFor = ""
		return src, 0
	}
	if p := m.players[cur.Kind]; p == nil || !p.Status().Running {
		m.waitFor = ""
		return src, 0
	}
	if key := sourceKey(src); m.waitFor != key {
		m.waitFor, m.waitSince = key, now
	}
	left := switchTimeout - now.Sub(m.waitSince)
	if left <= 0 {
		m.log.Warn("source not ready in time; showing it anyway", "source", src.Name)
		m.waitFor = ""
		return src, 0
	}
	p := m.players[src.Kind]
	if p == nil {
		m.waitFor = ""
		return src, 0
	}
	if p.Status().NoSignal {
		m.waitFor = ""
		return src, 0
	}
	if p.Status().Loading {
		return cur, left // a web page still loading; its player says when it's done
	}
	if present[src.Kind] {
		settle := settleTime - now.Sub(m.seenAt[src.Kind])
		if settle <= 0 {
			m.waitFor = ""
			return src, 0
		}
		left = min(left, settle)
	}
	return cur, left
}

// procParentPID returns a process's parent from /proc, or 0.
func procParentPID(pid int) int {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	// pid (comm) state ppid ...; comm may contain spaces and parentheses.
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 {
		return 0
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(f[1])
	return ppid
}

// descends reports whether pid is a child or grandchild (up to a few
// levels) of ancestor, using parent to look up a process's parent.
func descends(parent func(int) int, pid, ancestor int) bool {
	for i := 0; i < 4 && pid > 1; i++ {
		pid = parent(pid)
		if pid == ancestor {
			return true
		}
	}
	return false
}

// gstSink is the GStreamer element for the video_sink setting ("" leaves
// the players' default, waylandsink).
// gstSink is the GStreamer video sink for a player kind: v is the
// "Video playback" setting. Automatic ("") is glimagesink: with
// waylandsink, uxplay's YUV frames are refused by sway ("Invalid stride")
// and the NDI viewer's pipeline fails at its first frame ("Window has no
// size set"). Both checked on a NUC.
func gstSink(v string, k sources.Kind) string {
	switch {
	case v == "gl", v == "":
		return "glimagesink"
	case v == "wayland":
		return "waylandsink"
	}
	return ""
}

func workspace(k sources.Kind) string { return "rn-" + string(k) }

// placeWindows puts every new player window full screen on its kind's
// workspace (sway's own rule starts it on a hidden one) and reports which
// kinds have a window, the commands to run, and whether sway answered.
// Errors are logged: sway may not be up yet, and a later window event
// runs this again. Caller holds m.mu.
func (m *Manager) placeWindows(now time.Time) (map[sources.Kind]bool, []string, bool) {
	wins, err := m.comp.Windows()
	if err != nil {
		m.log.Debug("sway windows", "err", err)
		m.outputApplied = false // sway down or restarting: re-apply when back
		return nil, nil, false
	}
	if outs, err := m.comp.Outputs(); err == nil {
		m.outputs = outs
		if !m.outputApplied {
			m.applyOutput()
			m.outputApplied = true
		}
	}
	present := map[sources.Kind]bool{}
	seen := map[int64]bool{}
	m.winIDs = map[sources.Kind][]int64{}
	var cmds []string
	for k, p := range m.players {
		st := p.Status()
		for _, w := range wins {
			// A player's window may belong to a child process: the NDI
			// viewer shows video through a gst-launch it starts.
			if !(st.PID > 0 && (w.PID == st.PID || descends(m.opt.ParentPID, w.PID, st.PID))) && !(p.AppID() != "" && w.AppID == p.AppID()) {
				continue
			}
			present[k] = true
			seen[w.ID] = true
			m.winIDs[k] = append(m.winIDs[k], w.ID)
			if !m.placed[w.ID] {
				c := fmt.Sprintf("[con_id=%d]", w.ID)
				cmds = append(cmds, c+" move container to workspace "+workspace(k), c+" fullscreen enable")
				m.placed[w.ID] = true
			}
		}
		if !present[k] {
			delete(m.seenAt, k)
		} else if m.seenAt[k].IsZero() {
			m.seenAt[k] = now
		}
		if wa, ok := p.(players.WindowAware); ok {
			wa.WindowChanged(present[k])
		}
	}
	for id := range m.placed {
		if !seen[id] {
			delete(m.placed, id)
		}
	}
	return present, cmds, true
}

// outputTransform is sway's output transform for a rotation and flips.
// sway's flips are left to right; top to bottom is that plus a half turn.
func outputTransform(rotation int, mirror, flipVertical bool) string {
	if flipVertical {
		mirror, rotation = !mirror, (rotation+180)%360
	}
	if mirror {
		return map[int]string{0: "flipped", 90: "flipped-90", 180: "flipped-180", 270: "flipped-270"}[rotation]
	}
	return map[int]string{0: "normal", 90: "90", 180: "180", 270: "270"}[rotation]
}

// applyOutput configures the output mode and rotation.
func (m *Manager) applyOutput() {
	out := m.set.Output
	if out == "" {
		out = "*"
	}
	cmd := "output " + out + " transform " + outputTransform(m.set.Rotation, m.set.Mirror, m.set.FlipVertical)
	if m.set.Resolution != "" {
		res := m.set.Resolution
		if i := strings.IndexByte(res, '@'); i > 0 {
			res = res[:i] + "@" + res[i+1:] + "Hz"
		}
		cmd += " mode " + res
	}
	cmds := []string{cmd}
	if m.set.Output != "" {
		for _, k := range kinds {
			cmds = append(cmds, "workspace "+workspace(k)+" output "+m.set.Output)
		}
	}
	if err := m.comp.Run(strings.Join(cmds, "; ")); err != nil {
		m.log.Warn("sway output config", "err", err)
	}
}

// ---- status ----

type liveStatus struct {
	connected bool
	res, fps  string
}

func (m *Manager) currentLive() liveStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.players[m.shown.Kind]
	if p == nil || !m.started {
		return liveStatus{}
	}
	// Falling back to the idle screen because the selected source has no
	// signal (e.g. AirPlay chosen but nothing mirroring) is "No Source" for
	// the selection, not a live picture.
	if m.shown.Kind == sources.KindIdle && m.selected.Kind != sources.KindIdle {
		return liveStatus{}
	}
	st := p.Status()
	ls := liveStatus{connected: st.Connected, res: st.Resolution, fps: st.FrameRate}
	if ls.connected && ls.res == "" {
		for _, o := range m.outputs {
			if o.Active && (m.set.Output == "" || o.Name == m.set.Output) {
				ls.res = fmt.Sprintf("%dx%d", o.CurrentMode.Width, o.CurrentMode.Height)
				if ls.fps == "" && o.CurrentMode.Refresh > 0 {
					ls.fps = strconv.Itoa((o.CurrentMode.Refresh + 500) / 1000)
				}
				break
			}
		}
	}
	return ls
}

// statusLoop pushes live status to the sink. It compares against the
// sink's own status (rather than remembering what it sent) because
// sources.Manager.Select resets Connected after every Show.
// refreshLoop reloads the Web page every WebRefresh minutes while it is on
// screen. The test pattern, shown by the same player, is never reloaded.
func (m *Manager) refreshLoop(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	var since time.Time // when the page on screen was opened or last reloaded
	var showing sources.Source
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		every := time.Duration(m.settings().WebRefresh) * time.Minute
		m.mu.Lock()
		shown, p := m.shown, m.players[m.shown.Kind]
		m.mu.Unlock()
		if shown != showing {
			showing, since = shown, time.Now()
		}
		if every <= 0 || shown.Kind != sources.KindWeb || shown.Target == sources.TestPatternTarget || time.Since(since) < every {
			continue
		}
		since = time.Now()
		r, ok := p.(interface{ Reload() error })
		if !ok {
			continue
		}
		if err := r.Reload(); err != nil {
			m.log.Warn("web page refresh failed", "err", err)
		} else {
			m.log.Info("web page refreshed")
		}
	}
}

func (m *Manager) statusLoop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-m.statusKick:
		}
		m.sinkMu.Lock()
		sink := m.sink
		m.sinkMu.Unlock()
		if sink == nil {
			continue
		}
		list := sink.List()
		m.sinkMu.Lock()
		m.known = list
		m.sinkMu.Unlock()
		ls := m.currentLive()
		cur := sink.Status()
		if cur.Connected != ls.connected || cur.Resolution != ls.res || cur.FrameRate != ls.fps {
			sink.UpdateStatus(ls.connected, ls.res, ls.fps)
		}
	}
}

// ---- config.Section ----

// Name implements config.Section.
func (m *Manager) Name() string { return "display" }

// Title implements config.Section.
func (m *Manager) Title() string { return "Display" }

func (m *Manager) settings() Settings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.set
}

// Get implements config.Section.
func (m *Manager) Get() any {
	s := m.settings()
	if s.AirPlayPassword != "" {
		s.AirPlayPassword = maskedSecret
	}
	return s
}

// maskedSecret stands for the stored AirPlay password in Get; sending it
// back to Set keeps the password.
const maskedSecret = "********"

// Persist implements config.Persister: the store saves the real password.
func (m *Manager) Persist() any { return m.settings() }

// Set implements config.Section. Invalid input changes nothing; setting the
// same value twice is a no-op.
func (m *Manager) Set(raw json.RawMessage) error {
	s, err := parseSettings(raw)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.AirPlayPassword == maskedSecret {
		s.AirPlayPassword = m.set.AirPlayPassword
		if err := s.Validate(); err != nil {
			return err
		}
	}
	if reflect.DeepEqual(s, m.set) {
		return nil
	}
	prev := m.set
	m.set, m.rules = s, rulesFor(s)
	if m.opt.Audio != nil && (prev.AudioOutput != s.AudioOutput || prev.Volume != s.Volume) {
		m.opt.Audio.Set(s.AudioOutput, s.Volume)
	}
	if !m.started {
		return nil
	}
	// Only restart what the change affects: saving the web page address
	// or the idle message must not blank an AirPlay session or an NDI
	// feed. The Web player reloads by itself when its address changes
	// (reconcile starts it with the new target), and the Idle and Slides
	// pages read their settings live.
	for _, k := range kinds {
		if playerKey(k, prev) != playerKey(k, s) {
			m.rebuildPlayer(k)
		}
	}
	if prev.Output != s.Output || prev.Resolution != s.Resolution || prev.Rotation != s.Rotation || prev.Mirror != s.Mirror || prev.FlipVertical != s.FlipVertical {
		m.outputApplied = false // re-applied by layout
	}
	if err := m.reconcile(); err != nil {
		// Settings are valid but the current source can't show with them
		// (e.g. NDI viewer removed): fall back to Idle rather than fail.
		m.log.Warn("current source unavailable after settings change", "err", err)
		m.selected, m.selectedAt = builtin["Idle"], m.opt.Now()
		return m.reconcile()
	}
	return nil
}

// State is the display section's live status.
type State struct {
	Selected string                    `json:"selected"`
	Showing  string                    `json:"showing"`
	Reason   string                    `json:"reason"`
	Override bool                      `json:"airplay_override"`
	Players  map[string]players.Status `json:"players"`
	Audio    *audio.Status             `json:"audio,omitempty"`
	Error    string                    `json:"error,omitempty"`
}

// Status implements config.Section.
func (m *Manager) Status() any {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := State{Selected: m.selected.Name, Showing: m.shown.Name, Reason: m.decision.Reason, Override: m.set.AirPlayOverride, Players: map[string]players.Status{}}
	for k, p := range m.players {
		st.Players[string(k)] = p.Status()
	}
	if m.lastErr != nil {
		st.Error = m.lastErr.Error()
	}
	if m.opt.Audio != nil {
		a := m.opt.Audio.Status()
		st.Audio = &a
	}
	return st
}

// AirPlayInfo is the AirPlay receiver's state, for the dashboard.
type AirPlayInfo struct {
	Enabled     bool   `json:"enabled"`
	Name        string `json:"name"`
	Override    bool   `json:"override"`
	RequireCode bool   `json:"require_code"`
	// Access says in words who can connect.
	Access    string `json:"access"`
	Running   bool   `json:"running"`
	Connected bool   `json:"connected"`
	Code      string `json:"code,omitempty"`   // waiting for a phone to type it
	Client    string `json:"client,omitempty"` // e.g. "Anna's iPhone"
	Showing   bool   `json:"showing"`          // AirPlay is on screen now
}

var accessLabel = map[string]string{
	AccessOpen:     "Anyone on the network",
	AccessFirst:    "Code on screen, first time",
	AccessEvery:    "Code on screen, every time",
	AccessFixed:    "Fixed code",
	AccessPassword: "Password",
}

// AirPlay reports the AirPlay receiver's state.
func (m *Manager) AirPlay() AirPlayInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	in := AirPlayInfo{Enabled: m.set.AirPlayEnabled, Name: m.set.AirPlayName, Override: m.set.AirPlayOverride,
		RequireCode: m.set.AirPlayAccess != AccessOpen, Access: accessLabel[m.set.AirPlayAccess], Showing: m.shown.Kind == sources.KindAirPlay}
	if in.Name == "" {
		in.Name, _ = os.Hostname()
	}
	if p := m.players[sources.KindAirPlay]; p != nil {
		st := p.Status()
		in.Running, in.Connected, in.Code, in.Client = st.Running, st.Connected, st.PIN, st.Client
	}
	return in
}

// Notice is a message shown full screen on the idle screen, over whatever
// was showing, until cleared: a software update in progress.
type Notice struct {
	Title  string `json:"title"`            // "Updating"
	Detail string `json:"detail,omitempty"` // "Downloading 0.2.0"
	// Percent draws a progress bar (0-100); -1 for none.
	Percent int `json:"percent"`
}

// SetNotice shows n full screen on the idle screen, or with nil clears it
// and goes back to what was showing. Setting the same notice again is
// cheap.
func (m *Manager) SetNotice(n *Notice) {
	m.mu.Lock()
	defer m.mu.Unlock()
	same := (n == nil && m.notice == nil) || (n != nil && m.notice != nil && *n == *m.notice)
	if same {
		return
	}
	if n != nil {
		cp := *n
		n = &cp
	}
	changesScreen := (n == nil) != (m.notice == nil)
	m.notice = n
	if changesScreen && m.started {
		if err := m.reconcile(); err != nil {
			m.log.Warn("display: showing notice", "err", err)
		}
	}
}

func (m *Manager) currentNotice() *Notice {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.notice == nil {
		return nil
	}
	cp := *m.notice
	return &cp
}

// Identify shows the device's name and network address full screen for
// d (15 s if d <= 0), then whatever was showing before. It does not block
// for d: it returns once the name is on screen (the idle page has picked
// it up, or after about 2 s), or when ctx is done. Calling it again
// restarts the time.
func (m *Manager) Identify(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		d = 15 * time.Second
	}
	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return errors.New("display: not started")
	}
	m.identifyUntil = m.opt.Now().Add(d)
	seen := make(chan struct{})
	m.identifySeen = seen
	err := m.reconcile()
	m.mu.Unlock()
	if err != nil {
		return err
	}
	t := time.NewTimer(2 * time.Second)
	defer t.Stop()
	select {
	case <-seen:
	case <-t.C:
	case <-ctx.Done():
	}
	return nil
}

// ShowPairing shows a phone pairing code on the TV until until, with a
// QR code that opens the room's phone remote with the code filled in.
func (m *Manager) ShowPairing(code string, until time.Time) error {
	m.setupMu.Lock()
	port := m.setupPort
	m.setupMu.Unlock()
	url := ""
	if urls := DashboardURLs(setupIPs(localIPs()), port); len(urls) > 0 {
		url = urls[0] + "remote/"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started {
		return errors.New("display: not started")
	}
	m.pairCode, m.pairURL, m.pairUntil, m.pairRoom = code, url, until, ""
	return m.reconcile()
}

// ShowRoomPairing puts a code for pairing with nearby room from on the
// TV until until.
func (m *Manager) ShowRoomPairing(code, from string, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started {
		return errors.New("display: not started")
	}
	m.pairCode, m.pairURL, m.pairUntil, m.pairRoom = code, "", until, from
	return m.reconcile()
}

// HidePairing takes the pairing code off the TV.
func (m *Manager) HidePairing() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pairCode == "" {
		return
	}
	m.pairCode, m.pairURL, m.pairUntil, m.pairRoom = "", "", time.Time{}, ""
	if m.started {
		m.reconcile()
	}
}

// pairing returns the code and its QR link while one is showing, and the
// nearby room it's for ("" for a phone).
func (m *Manager) pairing() (code, url, room string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pairCode == "" || !m.opt.Now().Before(m.pairUntil) {
		return "", "", ""
	}
	return m.pairCode, m.pairURL, m.pairRoom
}

// identifying reports whether Identify is on; the idle page calling it
// marks the name as shown.
func (m *Manager) identifying(fromPage bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	on := m.opt.Now().Before(m.identifyUntil)
	if on && fromPage && m.identifySeen != nil {
		close(m.identifySeen)
		m.identifySeen = nil
	}
	return on
}

// SetSetupCode gives the idle screen the one-time code that the
// dashboard's first-run page asks for (auth.Auth.SetupCode). Without it
// the setup screen shows no code.
func (m *Manager) SetSetupCode(code func() string) {
	m.setupMu.Lock()
	m.setupCode = code
	m.setupMu.Unlock()
}

func (m *Manager) currentSetupCode() string {
	m.setupMu.Lock()
	f := m.setupCode
	m.setupMu.Unlock()
	if f == nil {
		return ""
	}
	return f()
}

// SetSetup lets the idle screen explain first-time setup: while needed
// returns true it shows the device's addresses and the dashboard URL
// (port is the dashboard's port; 80 is left out of the URL).
func (m *Manager) SetSetup(needed func() bool, port int) {
	m.setupMu.Lock()
	m.setupCheck, m.setupPort = needed, port
	m.setupMu.Unlock()
}

// Setup reports whether first-time setup is pending and the dashboard
// URLs to show for it.
func (m *Manager) Setup() (bool, []string) {
	m.setupMu.Lock()
	f, port := m.setupCheck, m.setupPort
	m.setupMu.Unlock()
	if f == nil || !f() {
		return false, nil
	}
	return true, DashboardURLs(setupIPs(localIPs()), port)
}

// cgnat is 100.64.0.0/10, the range Tailscale (and carrier NAT) uses:
// those addresses don't work from the room's network, so the setup
// screen leaves them out.
var cgnat = net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

func setupIPs(ips []string) []string {
	var out []string
	for _, s := range ips {
		if ip := net.ParseIP(s); ip != nil && cgnat.Contains(ip) {
			continue
		}
		if strings.HasPrefix(strings.ToLower(s), "fd7a:115c:a1e0:") { // Tailscale IPv6
			continue
		}
		out = append(out, s)
	}
	return out
}

// DashboardURLs turns addresses into dashboard links, IPv4 first.
func DashboardURLs(ips []string, port int) []string {
	var v4, v6 []string
	for _, ip := range ips {
		host := ip
		if strings.Contains(ip, ":") {
			host = "[" + ip + "]"
		}
		u := "http://" + host
		if port != 0 && port != 80 {
			u += ":" + strconv.Itoa(port)
		}
		u += "/"
		if strings.Contains(ip, ":") {
			v6 = append(v6, u)
		} else {
			v4 = append(v4, u)
		}
	}
	return append(v4, v6...)
}

// ---- real players ----

// DefaultPlayers builds the real players for settings s.
func (m *Manager) DefaultPlayers(kind sources.Kind, s Settings) players.Player {
	common := players.Common{
		Log:     m.log,
		EnvFunc: func() []string { return SessionEnv(m.opt.RuntimeDir) },
	}
	chromium := func(name string) players.ChromiumConfig {
		return players.ChromiumConfig{
			Binary:     m.opt.ChromiumPath,
			ProfileDir: filepath.Join(m.opt.StateDir, "chromium-"+name),
			AppID:      "roomnode-" + name,
		}
	}
	switch kind {
	case sources.KindAirPlay:
		name := s.AirPlayName
		if name == "" {
			name, _ = os.Hostname()
		}
		res := s.Resolution
		if i := strings.IndexByte(res, '@'); i > 0 {
			res = res[:i]
		}
		stdbuf, _ := exec.LookPath("stdbuf")
		return players.NewUxPlay(players.UxPlayConfig{Binary: m.opt.UxPlayPath, Name: name, Resolution: res, FPS: s.AirPlayFPS, Access: s.AirPlayAccess, PIN: s.AirPlayPIN, Password: s.AirPlayPassword, Stdbuf: stdbuf,
			KeyFile: filepath.Join(m.opt.StateDir, "airplay-key.pem"), Sink: gstSink(s.VideoSink, sources.KindAirPlay)}, common)
	case sources.KindWeb, sources.KindIdle, sources.KindPresentation:
		cfg := chromium(string(kind))
		// The Web page can be reloaded in place (Refresh).
		cfg.DevTools = kind == sources.KindWeb
		if kind == sources.KindWeb && s.WebZoom > 0 && s.WebZoom != 100 {
			// The Web page's zoom; the test pattern, shown by the same
			// player, always opens at 100%.
			zoom := "--force-device-scale-factor=" + strconv.FormatFloat(float64(s.WebZoom)/100, 'f', -1, 64)
			test := "http://" + m.opt.PagesAddr + "/test/"
			cfg.ArgsFor = func(url string) []string {
				if url == test {
					return nil
				}
				return []string{zoom}
			}
		}
		return players.NewChromium(kind, cfg, common)
	case sources.KindNDI:
		return players.NewNDI(players.NDIConfig{Command: m.opt.NDIViewerCmd, Sink: gstSink(s.VideoSink, sources.KindNDI)}, common)
	}
	return nil
}
