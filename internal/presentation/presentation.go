// Package presentation plays presentations: ordered slides (pictures,
// videos, web pages, NDI sources) that a room loops. They come from the
// orchestrator or are made on the device itself (local.go). It is the
// "presentation" config section: it keeps what the orchestrator sent,
// downloads the media to local disk so playback doesn't need the network,
// and says which slide is on screen at any moment.
//
// Which slide is on screen is a pure function of the clock (see At), so
// rooms playing the same presentation stay in step and a restart picks up
// where the loop is. See docs/design/presentations.md.
package presentation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Slide types.
const (
	TypeImage = "image"
	TypeVideo = "video"
	TypeWeb   = "web"
	TypeNDI   = "ndi"
	// TypePlaceholder is a slide planned but not made yet: Content is its
	// note. Rooms skip it; the editor fills it with a picture later.
	TypePlaceholder = "placeholder"
)

// Slide is one step of a presentation.
type Slide struct {
	Type string `json:"type"`
	// Content and SHA256 name a picture or video in the orchestrator's
	// content store.
	Content string `json:"content,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
	URL     string `json:"url,omitempty"`    // web
	Source  string `json:"source,omitempty"` // NDI source name
	// Seconds is how long the slide shows. 0: a picture's default, a
	// video's own length.
	Seconds float64 `json:"seconds,omitempty"`
	// LengthMS is a video's length as the orchestrator read it. The room
	// reads it itself only when this is missing.
	LengthMS int64 `json:"length_ms,omitempty"`
	// Off: kept, but skipped.
	Off bool `json:"off,omitempty"`
	// Fit is how a picture or video fills the screen (Fit*); "" uses the
	// presentation's.
	Fit string `json:"fit,omitempty"`
	// Size is a picture or video's size in bytes, as the orchestrator
	// knows it; 0 when not sent. The room checks its free space with it.
	Size int64 `json:"size,omitempty"`
	// Sound plays a stream's sound; streams are muted without it.
	// Videos always play theirs.
	Sound bool `json:"sound,omitempty"`
}

// Presentation is an ordered list of slides.
type Presentation struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Slides []Slide `json:"slides"`
	// Seconds is how long a picture shows when its slide doesn't say;
	// 0: ImageSeconds.
	Seconds float64 `json:"seconds,omitempty"`
	// Transition between pictures: TransitionFade ("" too) or
	// TransitionNone.
	Transition string `json:"transition,omitempty"`
	// Advance is AdvanceManual to hold each slide until Next or Previous;
	// "" moves on by the slides' times.
	Advance string `json:"advance,omitempty"`
	// Fit is how pictures and videos fill the screen (Fit*); "" is FitFit.
	Fit string `json:"fit,omitempty"`
}

// How a picture or video fills the screen. Rooms that don't know the
// setting show FitFit.
const (
	FitFit     = "fit"     // the whole picture, with bars if its shape differs
	FitFill    = "fill"    // covers the screen, cropping the edges
	FitStretch = "stretch" // covers the screen, distorted to its shape
)

// CleanFit returns fit if it's a known value, else "".
func CleanFit(fit string) string {
	switch fit {
	case FitFit, FitFill, FitStretch:
		return fit
	}
	return ""
}

// AdvanceManual: a presentation that stays on a slide until Next.
const AdvanceManual = "manual"

// Manual says whether the presentation waits for Next.
func (pr *Presentation) Manual() bool { return pr.Advance == AdvanceManual }

// Settings is the section's value, as the orchestrator sends it.
type Settings struct {
	// Playing is the ID of the presentation this room plays outside every
	// schedule entry; "" for none.
	Playing string `json:"playing"`
	// Schedule changes what plays by the time of day and week.
	Schedule      []Entry        `json:"schedule,omitempty"`
	Presentations []Presentation `json:"presentations"`
}

// ImageSeconds is how long a picture shows when its slide doesn't say.
const ImageSeconds = 10

// maxSeconds bounds one slide's time (a day).
const maxSeconds = 24 * 60 * 60

// Fetcher downloads a file from the orchestrator's content store.
type Fetcher interface {
	Download(ctx context.Context, name string, w io.Writer) error
}

// Prober returns a video file's length.
type Prober func(ctx context.Context, path string) (time.Duration, error)

// Options configure a Player.
type Options struct {
	Dir   string // where media is kept, e.g. /var/lib/roomnode/presentations
	Fetch Fetcher
	Probe Prober // default: gst-discoverer-1.0
	Log   *slog.Logger
	// OnChange is called when what can play changes: new settings, media
	// finished downloading, or the schedule moving on. The display
	// rechecks the screen.
	OnChange func()
	// Zone is the room's time zone (IANA name; "" is UTC). Schedules
	// follow it.
	Zone func() string
	// Now is the clock; default time.Now.
	Now func() time.Time
	// ClockOK says whether the clock can be trusted (internal/clock). While
	// it can't, the schedule is ignored and "playing" plays. nil: always.
	ClockOK func() bool
	// StatePath keeps the override (override.go) across restarts; "" keeps
	// it in memory only.
	StatePath string
	// LocalPath keeps the room's own presentations (local.go); "" keeps
	// them in memory only.
	LocalPath string
	// Free reads the disk's free space; default statfs.
	Free FreeFunc
	// OnProblems is called when Status's problems change, so they can be
	// reported at once.
	OnProblems func()
}

// Player is the "presentation" config section.
type Player struct {
	opt  Options
	kick chan struct{}

	mu       sync.Mutex
	set      Settings
	have     map[string]string        // sha256 -> file path, downloaded and checked
	length   map[string]time.Duration // sha256 -> video length
	done     int                      // files ready of total needed
	total    int
	syncing  bool
	syncErr  string
	problems []string                 // from the last download pass
	streams  map[string]streamTrouble // by URL
	lastSig  string                   // the problems last told to OnProblems
	lastSync time.Time
	ov       Override
	local    localState
}

// New returns a Player. Call Run to start downloading.
func New(opt Options) *Player {
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	if opt.Probe == nil {
		opt.Probe = Discover
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Free == nil {
		opt.Free = diskFree
	}
	p := &Player{opt: opt, kick: make(chan struct{}, 1), have: map[string]string{}, length: map[string]time.Duration{}}
	p.loadOverride()
	p.loadLocal()
	return p
}

// PushedWhole tells the fleet client the orchestrator sends the whole
// section, so a pushed section replaces the room's rather than being laid
// over it (a schedule line removed in the orchestrator must go).
func (p *Player) PushedWhole() bool { return true }

func (p *Player) Name() string  { return "presentation" }
func (p *Player) Title() string { return "Presentation" }

// Get returns the settings the orchestrator sent.
func (p *Player) Get() any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.set
}

// Set validates and stores new settings, and starts downloading what they
// need.
func (p *Player) Set(raw json.RawMessage) error {
	s, err := Parse(raw)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.set = s
	p.expireLocked(p.localNow())
	p.mu.Unlock()
	p.poke()
	p.changed()
	return nil
}

var (
	shaRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// contentRE is the orchestrator's rule for content names: no path
	// separators or control characters, no leading dot.
	contentRE = regexp.MustCompile(`^[^./\\\x00-\x1f\x7f][^/\\\x00-\x1f\x7f]{0,199}$`)
	extRE     = regexp.MustCompile(`^\.[a-z0-9]{1,8}$`)
)

// Parse decodes and checks settings. Slides of unknown types are dropped,
// so newer orchestrators don't break older devices.
func Parse(raw json.RawMessage) (Settings, error) {
	var s Settings
	if len(raw) == 0 || string(raw) == "null" {
		return s, nil
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return Settings{}, fmt.Errorf("presentation: %w", err)
	}
	ids := map[string]bool{}
	for i := range s.Presentations {
		pr := &s.Presentations[i]
		if pr.ID == "" || ids[pr.ID] || strings.HasPrefix(pr.ID, LocalPrefix) {
			return Settings{}, fmt.Errorf("presentation %q: missing or repeated id", pr.Name)
		}
		ids[pr.ID] = true
		pr.Fit = CleanFit(pr.Fit)
		kept := pr.Slides[:0]
		for j, sl := range pr.Slides {
			sl.Fit = CleanFit(sl.Fit)
			if sl.LengthMS < 0 || sl.LengthMS > maxSeconds*1000 {
				sl.LengthMS = 0 // a hint only: read the length here instead
			}
			if sl.Seconds < 0 || sl.Seconds > maxSeconds {
				return Settings{}, fmt.Errorf("presentation %q, slide %d: time must be between 0 and 24 hours", pr.Name, j+1)
			}
			switch sl.Type {
			case TypeImage, TypeVideo:
				if !contentRE.MatchString(sl.Content) || !shaRE.MatchString(sl.SHA256) {
					return Settings{}, fmt.Errorf("presentation %q, slide %d: bad content name or checksum", pr.Name, j+1)
				}
			case TypeWeb:
				u, err := url.Parse(sl.URL)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					return Settings{}, fmt.Errorf("presentation %q, slide %d: %q isn't a web address", pr.Name, j+1, sl.URL)
				}
			case TypeNDI:
				if strings.TrimSpace(sl.Source) == "" {
					return Settings{}, fmt.Errorf("presentation %q, slide %d: no NDI source", pr.Name, j+1)
				}
			case TypeStream:
				if _, err := streamURL(sl.URL); err != nil {
					return Settings{}, fmt.Errorf("presentation %q, slide %d: %q isn't a stream address", pr.Name, j+1, sl.URL)
				}
			case TypePlaceholder:
				sl.SHA256, sl.URL, sl.Source = "", "", ""
			default:
				continue
			}
			kept = append(kept, sl)
		}
		pr.Slides = kept
	}
	if s.Playing != "" && !ids[s.Playing] {
		return Settings{}, fmt.Errorf("presentation: playing %q isn't one of the presentations sent", s.Playing)
	}
	if len(s.Schedule) > maxEntries {
		return Settings{}, fmt.Errorf("presentation: a schedule can have %d entries at most", maxEntries)
	}
	for i, e := range s.Schedule {
		if err := e.Check(ids); err != nil {
			return Settings{}, fmt.Errorf("presentation: schedule entry %d %v", i+1, err)
		}
	}
	return s, nil
}

// Status is what the dashboard and orchestrator show.
type Status struct {
	Playing string `json:"playing,omitempty"` // presentation name
	Next    string `json:"next,omitempty"`    // what the schedule plays next ("Nothing" for none)
	NextAt  string `json:"next_at,omitempty"` // when, RFC 3339 in the room's time zone
	Slides  int    `json:"slides"`            // slides that can play now
	// Override: what the room plays instead of the schedule (a name, or
	// "Nothing"), who chose it and until when (RFC 3339; "" until changed).
	Override   string `json:"override,omitempty"`
	By         string `json:"by,omitempty"`
	Until      string `json:"until,omitempty"`
	Paused     bool   `json:"paused,omitempty"`
	OwnPlace   bool   `json:"own_place,omitempty"` // moved off the shared timing by Previous/Next
	Downloaded int    `json:"downloaded"`
	ToDownload int    `json:"to_download"`
	Error      string `json:"error,omitempty"`
	// Problems are what stops presentations playing as they should: a
	// download that failed, not enough space, nothing that can play.
	Problems []string `json:"problems,omitempty"`
	Storage  Storage  `json:"storage"`
}

func (p *Player) Status() any {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := Status{Downloaded: p.done, ToDownload: p.total, Error: p.syncErr, Storage: p.storageLocked()}
	st.Problems = append(st.Problems, p.problems...)
	st.Problems = append(st.Problems, p.streamProblemsLocked()...)
	if s := st.Storage; s.Total > 0 && s.Free < s.Reserve {
		st.Problems = append(st.Problems, fmt.Sprintf("Storage almost full: %s free.", GB(s.Free)))
	}
	now := p.localNow()
	if at, id, ok := p.schedLocked().nextChange(now); ok {
		st.Next, st.NextAt = "Nothing", at.Format(time.RFC3339)
		if pr := p.byIDLocked(id); pr != nil {
			st.Next = pr.Name
		}
	}
	if len(p.set.Schedule) > 0 && !p.clockOK() && st.Error == "" {
		st.Error = "The schedule starts once the room's clock is set (it needs the internet once)."
	}
	if p.ov.active(now) {
		st.Override, st.By = "Nothing", p.ov.By
		if pr := p.byIDLocked(*p.ov.Playing); pr != nil {
			st.Override = pr.Name
		}
		if !p.ov.Until.IsZero() {
			st.Until = p.ov.Until.In(now.Location()).Format(time.RFC3339)
		}
	}
	if pr := p.playingLocked(now); pr != nil {
		st.Paused = p.ov.PosID == pr.ID && p.ov.Paused
		st.OwnPlace = p.ov.PosID == pr.ID && !p.ov.Paused && p.ov.Shift != 0
		st.Playing = pr.Name
		st.Slides = len(p.readyLocked(pr))
		if n := p.noLengthLocked(pr); n > 0 {
			st.Problems = append(st.Problems, fmt.Sprintf("%s: %d video slide(s) skipped: the video's length can't be read. Set the slide's seconds.", pr.Name, n))
		}
		if st.Slides == 0 && !p.syncing && p.playableLocked(pr) {
			st.Problems = append(st.Problems, fmt.Sprintf("%s is playing but has no slides that can play.", pr.Name))
		}
	}
	return st
}

// noLengthLocked counts downloaded video slides that are skipped because
// they have no set time and their length couldn't be read.
func (p *Player) noLengthLocked(pr *Presentation) int {
	n := 0
	for _, sl := range pr.Slides {
		if _, have := p.have[sl.SHA256]; sl.Type == TypeVideo && have && sl.Seconds <= 0 && sl.LengthMS <= 0 && p.length[sl.SHA256] <= 0 {
			n++
		}
	}
	return n
}

// Assigned reports whether the room has a presentation to play.
// PlayingID is the ID of the presentation this room plays, "" for none.
func (p *Player) PlayingID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if pr := p.playingLocked(p.localNow()); pr != nil {
		return pr.ID
	}
	return ""
}

// Assigned says whether the room has a presentation (the orchestrator's or
// its own), so the Presentation source is listed.
func (p *Player) Assigned() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.set.Presentations) > 0 || len(p.local.Presentations) > 0
}

// clockOK says whether the schedule can be followed.
func (p *Player) clockOK() bool { return p.opt.ClockOK == nil || p.opt.ClockOK() }

// schedLocked is the schedule that plays now: the orchestrator's when it
// chooses anything, else the room's own (its schedule, and its default for
// any other time); without the schedule while the clock can't be trusted.
func (p *Player) schedLocked() Settings {
	s := p.set
	if !s.anyPlays() {
		s = Settings{Playing: p.local.Default, Schedule: p.local.Schedule}
	}
	if len(s.Schedule) > 0 && !p.clockOK() {
		s.Schedule = nil
	}
	return s
}

// localNow is the clock in the room's time zone.
func (p *Player) localNow() time.Time {
	return inZone(p.opt.Now(), p.opt.Zone)
}

func inZone(t time.Time, zone func() string) time.Time {
	if zone != nil {
		if loc, err := time.LoadLocation(zone()); err == nil {
			return t.In(loc)
		}
	}
	return t.UTC()
}

// playingLocked is the presentation playing at t, if any: the override's
// or the schedule's.
func (p *Player) playingLocked(t time.Time) *Presentation {
	return p.byIDLocked(p.currentIDLocked(t))
}

func (p *Player) byIDLocked(id string) *Presentation {
	if id == "" {
		return nil
	}
	for i := range p.set.Presentations {
		if p.set.Presentations[i].ID == id {
			return &p.set.Presentations[i]
		}
	}
	if i := p.localIndexLocked(id); i >= 0 {
		return &p.local.Presentations[i]
	}
	return nil
}

// Item is a slide ready to play, with its time and local file.
type Item struct {
	Slide
	Index    int           // position in the presentation
	Duration time.Duration // how long it shows
	Path     string        // local file for pictures and videos
}

// readyLocked returns the playing presentation's slides that can play now:
// media downloaded (and a video's length known), in order.
func (p *Player) readyLocked(pr *Presentation) []Item {
	var out []Item
	for i, sl := range pr.Slides {
		if sl.Off || sl.Type == TypePlaceholder {
			continue
		}
		it := Item{Slide: sl, Index: i}
		if it.Fit == "" {
			it.Fit = pr.Fit
		}
		if it.Fit == "" {
			it.Fit = FitFit
		}
		switch sl.Type {
		case TypeImage, TypeVideo:
			path, ok := p.have[sl.SHA256]
			if !ok {
				continue
			}
			it.Path = path
		}
		switch {
		case sl.Seconds > 0:
			it.Duration = time.Duration(sl.Seconds * float64(time.Second))
		case sl.Type == TypeVideo && sl.LengthMS > 0:
			it.Duration = time.Duration(sl.LengthMS) * time.Millisecond
		case sl.Type == TypeVideo:
			it.Duration = p.length[sl.SHA256]
		case pr.Seconds > 0:
			it.Duration = time.Duration(pr.Seconds * float64(time.Second))
		default:
			it.Duration = ImageSeconds * time.Second
		}
		if it.Duration <= 0 {
			continue
		}
		out = append(out, it)
	}
	return out
}

// epoch is the fixed start of every loop. Rooms with the same presentation
// show the same slide at the same moment.
var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// Now is what is on screen at a moment of the loop.
type Now struct {
	Item
	Elapsed time.Duration // into this slide
	Left    time.Duration // until the next slide
	Next    *Item         // the slide after, for preloading; nil with one slide
	// Key changes each time a slide starts, even when a one-slide
	// presentation shows the same slide again.
	Key    string
	Index  int  // of the slide in the loop
	Paused bool // held by Pause: a video holds its frame
	Manual bool // stays until Next or Previous: Left is 0
	// Transition between pictures (TransitionFade or TransitionNone).
	Transition string
}

// At returns the slide on screen at t, or false when nothing can play.
func (p *Player) At(t time.Time) (Now, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pr := p.playingLocked(inZone(t, p.opt.Zone))
	if pr == nil {
		return Now{}, false
	}
	var n Now
	var ok bool
	if pr.Manual() {
		n, ok = p.manualAtLocked(pr.ID, p.readyLocked(pr), t)
	} else {
		n, ok = at(pr.ID, p.readyLocked(pr), p.loopTimeLocked(pr.ID, t))
	}
	n.Paused = ok && p.ov.PosID == pr.ID && p.ov.Paused
	n.Transition = TransitionFade
	if pr.Transition == TransitionNone {
		n.Transition = TransitionNone
	}
	return n, ok
}

func at(id string, items []Item, t time.Time) (Now, bool) {
	var total time.Duration
	for _, it := range items {
		total += it.Duration
	}
	if total <= 0 {
		return Now{}, false
	}
	since := t.Sub(epoch)
	loop := since / total
	pos := since % total
	if pos < 0 {
		pos += total
		loop--
	}
	for i, it := range items {
		if pos < it.Duration {
			n := Now{Item: it, Elapsed: pos, Left: it.Duration - pos, Key: fmt.Sprintf("%s/%d/%d", id, loop, i), Index: i}
			if len(items) > 1 {
				next := items[(i+1)%len(items)]
				n.Next = &next
			}
			return n, true
		}
		pos -= it.Duration
	}
	return Now{}, false // not reached
}

// MediaPath returns the local file for a downloaded checksum.
func (p *Player) MediaPath(sum string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	path, ok := p.have[sum]
	return path, ok
}

func (p *Player) poke() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

func (p *Player) changed() {
	if p.opt.OnChange != nil {
		p.opt.OnChange()
	}
}

// Retry intervals: after a failed download, and the periodic check.
var (
	retryEvery = time.Minute
	checkEvery = 15 * time.Minute
)

// Run downloads media until ctx is done: when settings change, after a
// failure, and now and then in case a file went missing.
func (p *Player) Run(ctx context.Context) {
	p.scan(ctx)
	p.changed()
	go p.follow(ctx)
	for {
		err := p.sync(ctx)
		wait := checkEvery
		if err != nil {
			wait = retryEvery
		}
		select {
		case <-ctx.Done():
			return
		case <-p.kick:
		case <-time.After(wait):
		}
	}
}

// follow tells the display when the schedule moves on. It wakes at the
// next change, and at least every 30 s so a changed clock or time zone is
// noticed.
func (p *Player) follow(ctx context.Context) {
	p.mu.Lock()
	last := p.currentIDLocked(p.localNow())
	p.mu.Unlock()
	for {
		wait := 30 * time.Second
		p.mu.Lock()
		now := p.localNow()
		if at, _, ok := p.schedLocked().nextChange(now); ok && at.Sub(now) < wait {
			wait = at.Sub(now) + 50*time.Millisecond
		}
		if u := p.ov.Until; p.ov.Playing != nil && !u.IsZero() && u.Sub(now) < wait {
			wait = max(u.Sub(now), 0) + 50*time.Millisecond
		}
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		p.mu.Lock()
		now = p.localNow()
		expired := p.expireLocked(now)
		cur := p.currentIDLocked(now)
		p.mu.Unlock()
		if cur != last || expired {
			last = cur
			p.opt.Log.Info("presentation", "playing", cur)
			p.changed()
		}
	}
}

// scan loads files already downloaded (named by checksum) so playback
// starts at boot without the network.
func (p *Player) scan(ctx context.Context) {
	ents, err := os.ReadDir(p.opt.Dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		sum := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		if !e.Type().IsRegular() || !shaRE.MatchString(sum) {
			continue
		}
		path := filepath.Join(p.opt.Dir, e.Name())
		p.mu.Lock()
		p.have[sum] = path
		p.mu.Unlock()
		if isVideoExt(path) {
			p.probe(ctx, sum, path)
		}
	}
}

func (p *Player) probe(ctx context.Context, sum, path string) {
	d, err := p.opt.Probe(ctx, path)
	if err != nil {
		p.opt.Log.Warn("can't read a video's length; it plays only with a set time", "file", path, "err", err)
		return
	}
	p.mu.Lock()
	p.length[sum] = d
	p.mu.Unlock()
}

func isVideoExt(path string) bool {
	return slices.Contains([]string{".mp4", ".m4v", ".mov", ".webm"}, strings.ToLower(filepath.Ext(path)))
}

// needed returns the media every presentation the orchestrator sent uses,
// by checksum.
func (s Settings) needed() map[string]Slide {
	out := map[string]Slide{}
	for _, pr := range s.Presentations {
		for _, sl := range pr.Slides {
			if sl.Type == TypeImage || sl.Type == TypeVideo {
				out[sl.SHA256] = sl
			}
		}
	}
	return out
}

// playableLocked reports whether pr has a slide meant to play (on, and
// not a placeholder).
func (p *Player) playableLocked(pr *Presentation) bool {
	for _, sl := range pr.Slides {
		if !sl.Off && sl.Type != TypePlaceholder {
			return true
		}
	}
	return false
}

// sync downloads missing media, most needed first, and deletes media no
// presentation uses. It keeps the reserve free: when a presentation
// doesn't fit, media only later presentations use is deleted to make
// room, and if that isn't enough the presentation is skipped.
func (p *Player) sync(ctx context.Context) error {
	p.mu.Lock()
	need := p.set.needed()
	order := p.orderLocked(p.localNow())
	p.syncing = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.syncing = false
		p.lastSync = time.Now()
		p.mu.Unlock()
	}()
	if err := os.MkdirAll(p.opt.Dir, 0o755); err != nil {
		p.setErr(err)
		return err
	}
	// rank: the first presentation (in order) that uses each file.
	rank := map[string]int{}
	for r, pr := range order {
		for _, sl := range pr.Slides {
			if _, ok := rank[sl.SHA256]; !ok && (sl.Type == TypeImage || sl.Type == TypeVideo) {
				rank[sl.SHA256] = r
			}
		}
	}
	// Prune first, to make room. The room's own pictures stay; they are
	// read under the same lock as the files, so a picture just uploaded is
	// kept.
	p.mu.Lock()
	local := p.localSumsLocked()
	for sum, path := range p.have {
		if _, ok := need[sum]; !ok && !local[sum] {
			p.removeLocked(sum, path)
		}
	}
	p.mu.Unlock()
	// evict deletes files only presentations after r use, least needed
	// first, until size more bytes fit. It reports whether they do.
	evict := func(r int, size int64) bool {
		for !p.room(size) {
			p.mu.Lock()
			worst, wsum := r, ""
			for sum := range p.have {
				if fr, ok := rank[sum]; ok && fr > worst && !local[sum] {
					worst, wsum = fr, sum
				}
			}
			if wsum != "" {
				p.opt.Log.Info("presentation media evicted", "file", need[wsum].Content, "for", order[r].Name)
				p.removeLocked(wsum, p.have[wsum])
			}
			p.mu.Unlock()
			if wsum == "" {
				return false
			}
			p.changed()
		}
		return true
	}
	var problems []string
	var errs []error
	var connErr error
	seen := map[string]bool{}
	for r, pr := range order {
		for _, sl := range pr.Slides {
			sum := sl.SHA256
			if (sl.Type != TypeImage && sl.Type != TypeVideo) || seen[sum] {
				continue
			}
			seen[sum] = true
			p.mu.Lock()
			_, ok := p.have[sum]
			p.mu.Unlock()
			if ok {
				continue
			}
			if p.opt.Fetch == nil {
				connErr = errors.New("not connected to an orchestrator")
				errs = append(errs, connErr)
				break
			}
			if !evict(r, sl.Size) {
				problems = append(problems, fmt.Sprintf("Not enough space to download %s.", pr.Name))
				break // the rest of it waits too
			}
			path, err := p.download(ctx, sl)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				problems = append(problems, fmt.Sprintf("Couldn't download %s for %s: %v.", sl.Content, pr.Name, err))
				errs = append(errs, fmt.Errorf("%s: %w", sl.Content, err))
				continue
			}
			p.mu.Lock()
			p.have[sum] = path
			p.mu.Unlock()
			if sl.Size <= 0 && !evict(r, 0) {
				// Its size wasn't known ahead: it didn't fit after all.
				p.mu.Lock()
				p.removeLocked(sum, path)
				p.mu.Unlock()
				problems = append(problems, fmt.Sprintf("Not enough space to download %s.", pr.Name))
				break
			}
			if sl.Type == TypeVideo {
				p.probe(ctx, sum, path)
			}
			p.changed()
		}
	}
	p.mu.Lock()
	done := 0
	for sum := range need {
		if _, ok := p.have[sum]; ok {
			done++
		}
	}
	p.done, p.total = done, len(need)
	p.problems = problems
	p.mu.Unlock()
	// Download failures are problems; Error is for the room not being
	// able to download at all.
	p.setErr(connErr)
	p.checkProblems()
	err := errors.Join(errs...)
	if err != nil && connErr == nil {
		p.opt.Log.Warn("presentation media download", "err", err)
	}
	return err
}

// localSumsLocked returns the room's own pictures' checksums.
func (p *Player) localSumsLocked() map[string]bool {
	out := map[string]bool{}
	for _, pr := range p.local.Presentations {
		for _, sl := range pr.Slides {
			out[sl.SHA256] = true
		}
	}
	return out
}

// removeLocked deletes a downloaded file.
func (p *Player) removeLocked(sum, path string) {
	os.Remove(path)
	delete(p.have, sum)
	delete(p.length, sum)
}

func (p *Player) setErr(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == nil {
		p.syncErr = ""
		return
	}
	p.syncErr = err.Error()
	p.opt.Log.Warn("presentation media download", "err", err)
}

// download fetches one file into the media folder, named by its checksum,
// and checks it.
func (p *Player) download(ctx context.Context, sl Slide) (string, error) {
	ext := strings.ToLower(filepath.Ext(sl.Content))
	if !extRE.MatchString(ext) {
		ext = ""
	}
	path := filepath.Join(p.opt.Dir, sl.SHA256+ext)
	tmp, err := os.CreateTemp(p.opt.Dir, ".download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	err = p.opt.Fetch.Download(ctx, sl.Content, io.MultiWriter(tmp, h))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sl.SHA256 {
		return "", fmt.Errorf("checksum mismatch (got %s)", got[:12])
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	return path, nil
}
