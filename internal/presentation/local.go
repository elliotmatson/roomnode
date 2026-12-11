package presentation

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Local presentations are made on the device itself (its dashboard): the
// room's own pictures, kept in the same media folder as the orchestrator's
// (named by checksum). The orchestrator's settings never touch them. They
// are kept in Options.LocalPath.

// localState is what LocalPath holds.
type localState struct {
	// Default plays when the orchestrator doesn't choose (no assigned
	// presentation or schedule) and no one pressed Play.
	Default string `json:"default,omitempty"`
	// Schedule is the room's own schedule (its presentations only), used
	// like Default when the orchestrator doesn't choose.
	Schedule      []Entry        `json:"schedule,omitempty"`
	Presentations []Presentation `json:"presentations"`
	// Reserve is the free space kept on the disk, in bytes; nil:
	// DefaultReserve.
	Reserve *int64 `json:"reserve,omitempty"`
}

// LocalPrefix starts every local presentation's ID, so it can't clash with
// the orchestrator's.
const LocalPrefix = "local-"

// Local presentation limits.
const (
	maxLocal       = 50
	maxLocalSlides = 500
	maxNameLen     = 100
)

// Errors a person can act on.
var (
	ErrNotLocal = errors.New("only this room's own presentations can be changed here")
	ErrName     = errors.New("a presentation needs a name (up to 100 characters)")
	ErrTooMany  = fmt.Errorf("a room can have %d presentations of its own at most", maxLocal)
	ErrFull     = fmt.Errorf("a presentation can have %d slides at most", maxLocalSlides)
	ErrNote     = errors.New("a placeholder needs a note (up to 100 characters)")
)

// Transitions between pictures.
const (
	TransitionFade = "fade"
	TransitionNone = "none"
)

// Info is a presentation in a list: the dashboard's, the orchestrator's
// Play menu, the remote's.
type Info struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Slides int    `json:"slides"`
	Local  bool   `json:"local,omitempty"`
}

// List returns every presentation the room has: the orchestrator's, then
// its own, each by name.
func (p *Player) List() []Info {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Info
	for _, group := range [][]Presentation{p.set.Presentations, p.local.Presentations} {
		start := len(out)
		for _, pr := range group {
			out = append(out, Info{ID: pr.ID, Name: pr.Name, Slides: len(pr.Slides), Local: strings.HasPrefix(pr.ID, LocalPrefix)})
		}
		sort.SliceStable(out[start:], func(i, j int) bool {
			return strings.ToLower(out[start+i].Name) < strings.ToLower(out[start+j].Name)
		})
	}
	return out
}

// Local returns a copy of the room's own presentation id.
func (p *Player) Local(id string) (Presentation, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i := p.localIndexLocked(id); i >= 0 {
		pr := p.local.Presentations[i]
		pr.Slides = append([]Slide(nil), pr.Slides...)
		return pr, true
	}
	return Presentation{}, false
}

// Default is the room's own presentation that plays when nothing else is
// chosen; "" for none.
func (p *Player) Default() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.local.Default
}

func (p *Player) localIndexLocked(id string) int {
	for i := range p.local.Presentations {
		if p.local.Presentations[i].ID == id {
			return i
		}
	}
	return -1
}

func cleanName(name string) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" || utf8.RuneCountInString(name) > maxNameLen {
		return "", ErrName
	}
	return name, nil
}

func newLocalID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return LocalPrefix + hex.EncodeToString(b)
}

// CreateLocal adds an empty presentation of the room's own and returns its
// ID.
func (p *Player) CreateLocal(name string) (string, error) {
	name, err := cleanName(name)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	if len(p.local.Presentations) >= maxLocal {
		p.mu.Unlock()
		return "", ErrTooMany
	}
	id := newLocalID()
	p.local.Presentations = append(p.local.Presentations, Presentation{ID: id, Name: name, Slides: []Slide{}})
	err = p.saveLocalLocked()
	p.mu.Unlock()
	p.changed()
	return id, err
}

// EditLocal changes a presentation's name, its seconds per picture
// (0: ImageSeconds) and transition.
func (p *Player) EditLocal(id, name string, seconds float64, transition, advance string) error {
	name, err := cleanName(name)
	if err != nil {
		return err
	}
	if seconds < 0 || seconds > maxSeconds {
		return errors.New("seconds per picture must be between 1 and 86400")
	}
	if transition != TransitionFade && transition != TransitionNone {
		transition = TransitionFade
	}
	if advance != AdvanceManual {
		advance = ""
	}
	return p.updateLocal(id, func(pr *Presentation) error {
		pr.Name, pr.Seconds, pr.Transition, pr.Advance = name, seconds, transition, advance
		return nil
	})
}

// SetFit sets how presentation id's pictures and videos fill the screen.
func (p *Player) SetFit(id, fit string) error {
	return p.updateLocal(id, func(pr *Presentation) error {
		pr.Fit = CleanFit(fit)
		return nil
	})
}

// SetSlideFit sets how slide i fills the screen; "" uses the
// presentation's.
func (p *Player) SetSlideFit(id string, i int, fit string) error {
	return p.updateLocal(id, func(pr *Presentation) error {
		if i < 0 || i >= len(pr.Slides) {
			return ErrNoSlide
		}
		pr.Slides[i].Fit = CleanFit(fit)
		return nil
	})
}

// SetSlideSound turns a stream slide's sound on or off.
func (p *Player) SetSlideSound(id string, i int, on bool) error {
	return p.updateLocal(id, func(pr *Presentation) error {
		if i < 0 || i >= len(pr.Slides) {
			return ErrNoSlide
		}
		if pr.Slides[i].Type != TypeStream {
			return errors.New("only streams have a sound setting")
		}
		pr.Slides[i].Sound = on
		return nil
	})
}

// DeleteLocal removes a presentation of the room's own. Its pictures are
// deleted once no presentation uses them.
func (p *Player) DeleteLocal(id string) error {
	p.mu.Lock()
	i := p.localIndexLocked(id)
	if i < 0 {
		p.mu.Unlock()
		return ErrNotLocal
	}
	p.local.Presentations = append(p.local.Presentations[:i], p.local.Presentations[i+1:]...)
	if p.local.Default == id {
		p.local.Default = ""
	}
	kept := p.local.Schedule[:0]
	for _, e := range p.local.Schedule {
		if e.Playing != id {
			kept = append(kept, e)
		}
	}
	p.local.Schedule = kept
	p.expireLocked(p.localNow())
	err := p.saveLocalLocked()
	p.mu.Unlock()
	p.poke() // prune its media
	p.changed()
	return err
}

// SetDefault chooses the room's own presentation that plays when nothing
// else is chosen; "" for none.
func (p *Player) SetDefault(id string) error {
	p.mu.Lock()
	if id != "" && p.localIndexLocked(id) < 0 {
		p.mu.Unlock()
		return ErrNotLocal
	}
	p.local.Default = id
	p.expireLocked(p.localNow())
	err := p.saveLocalLocked()
	p.mu.Unlock()
	p.changed()
	return err
}

// AddPlaceholder appends a placeholder slide with note (what the slide
// will be) to presentation id.
func (p *Player) AddPlaceholder(id, note string) error {
	note, err := cleanName(note)
	if err != nil {
		return ErrNote
	}
	return p.updateLocal(id, func(pr *Presentation) error {
		if len(pr.Slides) >= maxLocalSlides {
			return ErrFull
		}
		pr.Slides = append(pr.Slides, Slide{Type: TypePlaceholder, Content: note})
		return nil
	})
}

// FillPlaceholder puts the picture at path in place of placeholder slide
// i, keeping its place and whether it's off.
func (p *Player) FillPlaceholder(id string, i int, path, name string) error {
	return p.addPicture(id, path, name, i)
}

// AddPicture moves the picture at path (already checked, in the media
// folder or on the same disk) into the media folder under its checksum and
// appends it to presentation id as a slide named name.
func (p *Player) AddPicture(id, path, name string) error {
	return p.addPicture(id, path, name, -1)
}

// addPicture stores the picture and appends it, or (at >= 0) puts it in
// place of placeholder slide at.
func (p *Player) addPicture(id, path, name string, at int) error {
	sum, err := fileSum(path)
	if err != nil {
		os.Remove(path)
		return err
	}
	ext := strings.ToLower(filepath.Ext(path))
	if !extRE.MatchString(ext) {
		ext = ""
	}
	if err := os.MkdirAll(p.opt.Dir, 0o755); err != nil {
		os.Remove(path)
		return err
	}
	dst := filepath.Join(p.opt.Dir, sum+ext)
	p.mu.Lock()
	defer func() {
		p.mu.Unlock()
		p.changed()
	}()
	i := p.localIndexLocked(id)
	if i < 0 {
		os.Remove(path)
		return ErrNotLocal
	}
	pr := &p.local.Presentations[i]
	if at >= 0 && (at >= len(pr.Slides) || pr.Slides[at].Type != TypePlaceholder) {
		os.Remove(path)
		return ErrNoSlide
	}
	if at < 0 && len(pr.Slides) >= maxLocalSlides {
		os.Remove(path)
		return ErrFull
	}
	if have, ok := p.have[sum]; ok {
		os.Remove(path) // the same picture is already here
		dst = have
	} else if err := os.Rename(path, dst); err != nil {
		os.Remove(path)
		return err
	}
	p.have[sum] = dst
	if name = strings.TrimSpace(name); name == "" || !contentRE.MatchString(name) {
		name = sum[:12] + ext
	}
	sl := Slide{Type: TypeImage, Content: name, SHA256: sum}
	if at >= 0 {
		sl.Off = pr.Slides[at].Off
		pr.Slides[at] = sl
	} else {
		pr.Slides = append(pr.Slides, sl)
	}
	return p.saveLocalLocked()
}

func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SlideOff turns slide i off (kept, but skipped) or back on.
func (p *Player) SlideOff(id string, i int, off bool) error {
	return p.updateLocal(id, func(pr *Presentation) error {
		if i < 0 || i >= len(pr.Slides) {
			return ErrNoSlide
		}
		pr.Slides[i].Off = off
		return nil
	})
}

// MoveSlide moves slide i by step (-1 earlier, +1 later).
func (p *Player) MoveSlide(id string, i, step int) error {
	return p.updateLocal(id, func(pr *Presentation) error {
		j := i + step
		if i < 0 || i >= len(pr.Slides) || j < 0 || j >= len(pr.Slides) {
			return ErrNoSlide
		}
		pr.Slides[i], pr.Slides[j] = pr.Slides[j], pr.Slides[i]
		return nil
	})
}

// RemoveSlide removes slide i. Its picture is deleted once no presentation
// uses it.
func (p *Player) RemoveSlide(id string, i int) error {
	err := p.updateLocal(id, func(pr *Presentation) error {
		if i < 0 || i >= len(pr.Slides) {
			return ErrNoSlide
		}
		pr.Slides = append(pr.Slides[:i], pr.Slides[i+1:]...)
		return nil
	})
	if err == nil {
		p.poke()
	}
	return err
}

// ErrNoSlide: a slide number that isn't in the presentation.
var ErrNoSlide = errors.New("no such slide")

func (p *Player) updateLocal(id string, f func(*Presentation) error) error {
	p.mu.Lock()
	i := p.localIndexLocked(id)
	if i < 0 {
		p.mu.Unlock()
		return ErrNotLocal
	}
	if err := f(&p.local.Presentations[i]); err != nil {
		p.mu.Unlock()
		return err
	}
	err := p.saveLocalLocked()
	p.mu.Unlock()
	p.changed()
	return err
}

func (p *Player) saveLocalLocked() error {
	if p.opt.LocalPath == "" {
		return nil
	}
	b, err := json.MarshalIndent(p.local, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.opt.LocalPath), 0o755); err != nil {
		return err
	}
	tmp := p.opt.LocalPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p.opt.LocalPath)
}

// loadLocal reads LocalPath. A file that can't be read leaves the room
// with no presentations of its own (and logs why); it isn't overwritten
// until something changes.
func (p *Player) loadLocal() {
	if p.opt.LocalPath == "" {
		return
	}
	b, err := os.ReadFile(p.opt.LocalPath)
	if err != nil {
		return
	}
	var st localState
	if err := json.Unmarshal(b, &st); err != nil {
		p.opt.Log.Warn("can't read the room's own presentations", "file", p.opt.LocalPath, "err", err)
		return
	}
	kept := st.Presentations[:0]
	for _, pr := range st.Presentations {
		if !strings.HasPrefix(pr.ID, LocalPrefix) {
			continue
		}
		slides := pr.Slides[:0]
		for _, sl := range pr.Slides {
			if (sl.Type == TypeImage && shaRE.MatchString(sl.SHA256)) || sl.Type == TypePlaceholder {
				slides = append(slides, sl)
			}
		}
		pr.Slides = slides
		kept = append(kept, pr)
	}
	st.Presentations = kept
	p.local = st
	if st.Default != "" && p.localIndexLocked(st.Default) < 0 {
		p.local.Default = ""
	}
	ids := p.localIDsLocked()
	sched := p.local.Schedule[:0]
	for _, e := range p.local.Schedule {
		if e.Check(ids) == nil {
			sched = append(sched, e)
		}
	}
	p.local.Schedule = sched
}

func (p *Player) localIDsLocked() map[string]bool {
	ids := map[string]bool{}
	for _, pr := range p.local.Presentations {
		ids[pr.ID] = true
	}
	return ids
}

// LocalSchedule returns the room's own schedule.
func (p *Player) LocalSchedule() []Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Entry(nil), p.local.Schedule...)
}

// SetLocalSchedule replaces the room's own schedule. Entries may play only
// the room's own presentations (or nothing).
func (p *Player) SetLocalSchedule(entries []Entry) error {
	if len(entries) > maxEntries {
		return fmt.Errorf("a schedule can have %d lines at most", maxEntries)
	}
	p.mu.Lock()
	ids := p.localIDsLocked()
	for i, e := range entries {
		if err := e.Check(ids); err != nil {
			p.mu.Unlock()
			return &ScheduleError{Line: i + 1, Err: err}
		}
	}
	p.local.Schedule = append([]Entry(nil), entries...)
	p.expireLocked(p.localNow())
	err := p.saveLocalLocked()
	p.mu.Unlock()
	p.poke()
	p.changed()
	return err
}

// ScheduleError is a bad schedule line.
type ScheduleError struct {
	Line int
	Err  error
}

func (e *ScheduleError) Error() string { return fmt.Sprintf("line %d %v", e.Line, e.Err) }
func (e *ScheduleError) Unwrap() error { return e.Err }

// OrchestratorChooses says whether the orchestrator's settings choose what
// plays, so the room's own schedule and default are set aside.
func (p *Player) OrchestratorChooses() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.set.anyPlays()
}

// LocalWeek is what the room's own schedule plays on each of the 7 days
// from the day of start (the room's time zone): spans of a day.
func (p *Player) LocalWeek(start time.Time) []DaySpans {
	p.mu.Lock()
	s := Settings{Playing: p.local.Default, Schedule: append([]Entry(nil), p.local.Schedule...)}
	p.mu.Unlock()
	t := inZone(start, p.opt.Zone)
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	out := make([]DaySpans, 7)
	for i := range out {
		d := day.AddDate(0, 0, i)
		out[i] = DaySpans{Day: d, Spans: s.day(d)}
	}
	return out
}

// HasLocalFile says whether the room's own presentations were ever saved
// (so the old Slides pictures were moved over already).
func (p *Player) HasLocalFile() bool {
	if p.opt.LocalPath == "" {
		return true
	}
	_, err := os.Stat(p.opt.LocalPath)
	return err == nil
}

// ImportSlides makes the old Slides source's pictures (in name order,
// those in off turned off) a presentation of the room's own named
// "Slides", with its seconds per picture and transition, and makes it the
// default if def. The pictures are moved into the media folder. It writes
// LocalPath even with no pictures, so it runs once.
func (p *Player) ImportSlides(paths []string, off map[string]bool, seconds int, transition string, def bool) error {
	var errs []error
	if len(paths) > 0 {
		id, err := p.CreateLocal("Slides")
		if err != nil {
			return err
		}
		if seconds > 0 && seconds != ImageSeconds {
			if err := p.EditLocal(id, "Slides", float64(seconds), transition, ""); err != nil {
				errs = append(errs, err)
			}
		} else if err := p.EditLocal(id, "Slides", 0, transition, ""); err != nil {
			errs = append(errs, err)
		}
		for _, path := range paths {
			name := filepath.Base(path)
			if err := p.AddPicture(id, path, name); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
				continue
			}
			if off[name] {
				pr, _ := p.Local(id)
				p.SlideOff(id, len(pr.Slides)-1, true)
			}
		}
		if def {
			errs = append(errs, p.SetDefault(id))
		}
	}
	p.mu.Lock()
	errs = append(errs, p.saveLocalLocked())
	p.mu.Unlock()
	return errors.Join(errs...)
}
