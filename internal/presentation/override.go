package presentation

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Override is a choice made in the room (the remote, its dashboard or the
// orchestrator) on top of the schedule: a presentation to play for a
// while, and the loop's position after Previous, Pause or Next. It is kept
// in Options.StatePath, so it survives a restart.
type Override struct {
	// Playing is the presentation to play instead of the schedule's: an ID,
	// or "" for nothing. nil: the schedule decides.
	Playing *string `json:"playing,omitempty"`
	// Until is when the override ends; zero: when someone changes it.
	Until time.Time `json:"until,omitzero"`
	By    string    `json:"by,omitempty"` // who: "dashboard", "orchestrator", "link: Sam"

	// The loop's own position, for presentation PosID: it runs Shift behind
	// the shared timing, or is held at PausedAt (loop time) while paused.
	PosID    string        `json:"pos_id,omitempty"`
	Shift    time.Duration `json:"shift,omitempty"`
	Paused   bool          `json:"paused,omitempty"`
	PausedAt time.Time     `json:"paused_at,omitzero"`

	// A manual presentation's place: the ready slide Slide, shown since
	// SlideAt; Steps counts moves, so each one starts the slide afresh.
	Slide   int       `json:"slide,omitempty"`
	SlideAt time.Time `json:"slide_at,omitzero"`
	Steps   int       `json:"steps,omitempty"`
}

// manualAtLocked is what a manual presentation shows at t: the slide
// Previous and Next moved to (the first until then), however long ago.
func (p *Player) manualAtLocked(id string, items []Item, t time.Time) (Now, bool) {
	if len(items) == 0 {
		return Now{}, false
	}
	i, steps := 0, 0
	var elapsed time.Duration
	if p.ov.PosID == id {
		i, steps = ((p.ov.Slide%len(items))+len(items))%len(items), p.ov.Steps
		end := t
		if p.ov.Paused {
			end = p.ov.PausedAt
		}
		if !p.ov.SlideAt.IsZero() && end.After(p.ov.SlideAt) {
			elapsed = end.Sub(p.ov.SlideAt)
		}
	}
	n := Now{Item: items[i], Elapsed: elapsed, Key: fmt.Sprintf("%s/m%d/%d", id, steps, i), Index: i, Manual: true}
	if len(items) > 1 {
		next := items[(i+1)%len(items)]
		n.Next = &next
	}
	return n, true
}

// stepManualLocked moves a manual presentation by step slides.
func (p *Player) stepManualLocked(id string, items []Item, step int, t time.Time) {
	cur := 0
	if p.ov.PosID == id {
		cur = p.ov.Slide
	}
	p.ownPositionLocked(id, t)
	n := len(items)
	p.ov.Slide = (((cur + step) % n) + n) % n
	p.ov.SlideAt, p.ov.Steps = t, p.ov.Steps+1
	p.ov.Paused, p.ov.PausedAt = false, time.Time{}
}

func (o Override) active(t time.Time) bool {
	return o.Playing != nil && (o.Until.IsZero() || t.Before(o.Until))
}

// ErrNothingPlaying: Previous, Pause or Next with no presentation on.
var ErrNothingPlaying = errors.New("no presentation is playing")

// ErrUnknownPresentation: Play with an ID this room wasn't sent.
var ErrUnknownPresentation = errors.New("this room doesn't have that presentation")

// currentIDLocked is the presentation playing at local time t: the
// override's while it lasts, else the orchestrator's schedule's, else (the
// orchestrator chose nothing) the room's own schedule's.
func (p *Player) currentIDLocked(t time.Time) string {
	if p.ov.active(t) {
		return *p.ov.Playing
	}
	return p.schedLocked().scheduled(t)
}

// loopTimeLocked is the time the loop of presentation id is at, at clock
// time t: shifted or held by Previous, Pause and Next.
func (p *Player) loopTimeLocked(id string, t time.Time) time.Time {
	if p.ov.PosID != id {
		return t
	}
	if p.ov.Paused {
		return p.ov.PausedAt
	}
	return t.Add(-p.ov.Shift)
}

// Play plays presentation id (or nothing, for "") until until (zero: until
// someone changes it), whatever the schedule says.
func (p *Player) Play(id string, until time.Time, by string) error {
	p.mu.Lock()
	if id != "" && p.byIDLocked(id) == nil {
		p.mu.Unlock()
		return ErrUnknownPresentation
	}
	p.ov = Override{Playing: &id, Until: until, By: by}
	p.saveLocked()
	p.mu.Unlock()
	p.opt.Log.Info("presentation override", "playing", id, "until", until, "by", by)
	p.changed()
	return nil
}

// BackToSchedule drops the override and the loop's own position.
func (p *Player) BackToSchedule() {
	p.mu.Lock()
	had := p.ov != (Override{})
	p.ov = Override{}
	p.saveLocked()
	p.mu.Unlock()
	if had {
		p.opt.Log.Info("presentation back to schedule")
		p.changed()
	}
}

// Overridden says whether an override or the loop's own position is in
// effect.
func (p *Player) Overridden() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.localNow()
	return p.ov.active(t) || (p.ov.PosID != "" && p.ov.PosID == p.currentIDLocked(t))
}

// NextChange is when the schedule next changes what plays; zero if not
// within a week. The remote's "until the schedule's next change".
func (p *Player) NextChange() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	at, _, _ := p.schedLocked().nextChange(p.localNow())
	return at
}

// Next, Previous, Pause and Resume move the playing presentation's loop
// off the shared timing.
func (p *Player) Next() error {
	return p.move(1, func(n Now, items []Item) time.Duration { return n.Left + time.Millisecond })
}
func (p *Player) Previous() error { return p.move(-1, previous) }

// previous goes to the start of the slide, or to the slide before when the
// slide started less than 3 s ago.
func previous(n Now, items []Item) time.Duration {
	back := n.Elapsed
	if n.Elapsed < 3*time.Second && len(items) > 1 {
		back += items[(n.Index-1+len(items))%len(items)].Duration
	}
	return -back
}

func (p *Player) Pause() error  { return p.hold(true) }
func (p *Player) Resume() error { return p.hold(false) }

// move moves the loop by what step returns, or a manual presentation by
// slides slides.
func (p *Player) move(slides int, step func(Now, []Item) time.Duration) error {
	p.mu.Lock()
	t := p.opt.Now()
	pr := p.playingLocked(inZone(t, p.opt.Zone))
	if pr == nil {
		p.mu.Unlock()
		return ErrNothingPlaying
	}
	items := p.readyLocked(pr)
	if pr.Manual() {
		if len(items) == 0 {
			p.mu.Unlock()
			return ErrNothingPlaying
		}
		p.stepManualLocked(pr.ID, items, slides, t)
		p.saveLocked()
		p.mu.Unlock()
		p.changed()
		return nil
	}
	n, ok := at(pr.ID, items, p.loopTimeLocked(pr.ID, t))
	if !ok {
		p.mu.Unlock()
		return ErrNothingPlaying
	}
	p.ownPositionLocked(pr.ID, t)
	d := step(n, items)
	if p.ov.Paused {
		p.ov.PausedAt = p.ov.PausedAt.Add(d)
	} else {
		p.ov.Shift -= d
	}
	p.saveLocked()
	p.mu.Unlock()
	p.changed()
	return nil
}

func (p *Player) hold(pause bool) error {
	p.mu.Lock()
	t := p.opt.Now()
	pr := p.playingLocked(inZone(t, p.opt.Zone))
	if pr == nil {
		p.mu.Unlock()
		return ErrNothingPlaying
	}
	p.ownPositionLocked(pr.ID, t)
	if pr.Manual() {
		// The slide stays either way; Pause holds a video's frame.
		switch {
		case pause && !p.ov.Paused:
			if p.ov.SlideAt.IsZero() {
				p.ov.SlideAt = t
			}
			p.ov.PausedAt, p.ov.Paused = t, true
		case !pause && p.ov.Paused:
			p.ov.SlideAt = p.ov.SlideAt.Add(t.Sub(p.ov.PausedAt))
			p.ov.Paused, p.ov.PausedAt = false, time.Time{}
		}
		p.saveLocked()
		p.mu.Unlock()
		p.changed()
		return nil
	}
	switch {
	case pause && !p.ov.Paused:
		p.ov.PausedAt, p.ov.Paused = t.Add(-p.ov.Shift), true
	case !pause && p.ov.Paused:
		p.ov.Shift, p.ov.Paused = t.Sub(p.ov.PausedAt), false
	}
	p.saveLocked()
	p.mu.Unlock()
	p.changed()
	return nil
}

// ownPositionLocked starts a position of its own for presentation id, at
// the shared timing, unless it has one.
func (p *Player) ownPositionLocked(id string, t time.Time) {
	if p.ov.PosID != id {
		p.ov.PosID, p.ov.Shift, p.ov.Paused, p.ov.PausedAt = id, 0, false, time.Time{}
		p.ov.Slide, p.ov.SlideAt, p.ov.Steps = 0, time.Time{}, 0
	}
}

// expireLocked ends an override that ran out, and a loop position for a
// presentation that's no longer playing. It reports whether anything
// changed.
func (p *Player) expireLocked(t time.Time) bool {
	changed := false
	if p.ov.Playing != nil && !p.ov.active(t) {
		p.ov.Playing, p.ov.Until, p.ov.By = nil, time.Time{}, ""
		changed = true
	}
	if p.ov.Playing != nil && *p.ov.Playing != "" && p.byIDLocked(*p.ov.Playing) == nil {
		p.ov.Playing, p.ov.Until, p.ov.By = nil, time.Time{}, "" // its presentation was deleted
		changed = true
	}
	if p.ov.PosID != "" && p.ov.PosID != p.currentIDLocked(t) {
		p.ov.PosID, p.ov.Shift, p.ov.Paused, p.ov.PausedAt = "", 0, false, time.Time{}
		p.ov.Slide, p.ov.SlideAt, p.ov.Steps = 0, time.Time{}, 0
		changed = true
	}
	if changed {
		p.saveLocked()
	}
	return changed
}

func (p *Player) saveLocked() {
	if p.opt.StatePath == "" {
		return
	}
	if p.ov == (Override{}) {
		os.Remove(p.opt.StatePath)
		return
	}
	b, _ := json.Marshal(p.ov)
	tmp := p.opt.StatePath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		os.Rename(tmp, p.opt.StatePath)
	}
}

func (p *Player) loadOverride() {
	if p.opt.StatePath == "" {
		return
	}
	b, err := os.ReadFile(p.opt.StatePath)
	if err != nil {
		return
	}
	var o Override
	if json.Unmarshal(b, &o) == nil {
		p.ov = o
	}
	os.MkdirAll(filepath.Dir(p.opt.StatePath), 0o755)
}
