package addons

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
)

// Settings is implemented by every add-on's settings struct (via Base).
type Settings interface{ IsEnabled() bool }

// Base carries the enabled flag every add-on has. Embed it.
type Base struct {
	Enabled bool `json:"enabled"`
}

// IsEnabled implements Settings.
func (b Base) IsEnabled() bool { return b.Enabled }

// File is one rendered config file.
type File struct {
	Path  string // absolute
	Data  []byte
	Mode  fs.FileMode // 0 means 0644
	Group string      // optional owning group
}

// Plan is everything an add-on wants on disk for given settings.
type Plan struct {
	Files []File
	// Units are full generated unit files written to Env.UnitDir, keyed by
	// unit name. A spec with GeneratedUnit set must provide its main unit here.
	Units map[string]string
	// DropIns are written to Env.UnitDir/<unit>.d/roomnode.conf, keyed by unit
	// name. They let roomnode reconfigure a packaged or pre-existing unit
	// without touching its unit file; removing them restores the original.
	DropIns map[string]string
}

// Paths are the per-add-on locations a Plan may use.
type Paths struct {
	Dir     string // writable dir for this add-on
	UnitDir string
}

// ApplyArgs is passed to Spec.Apply.
type ApplyArgs[T Settings] struct {
	Env     Env
	Paths   Paths
	Next    T
	Prev    T
	First   bool // first apply since roomnoded started (e.g. after boot)
	Changed bool // rendered files or units changed on disk
	// Self returns the add-on's current settings later on, for background
	// work started by Apply (e.g. re-sharing a replugged USB device).
	Self func() T
}

// Spec describes one add-on. Addon[T] turns it into a config.Section.
type Spec[T Settings] struct {
	Name, Title string
	// Summary is one short line saying what the add-on does, for the
	// dashboard's list of services.
	Summary string
	// Unit is the systemd unit that runs the add-on.
	Unit string
	// GeneratedUnit means roomnode writes Unit itself (into UnitDir) and
	// starts/stops it at runtime; otherwise Unit is packaged and is
	// enabled/disabled with `systemctl enable|disable --now`.
	GeneratedUnit bool
	Defaults      T
	Fields        []config.Field
	// Validate checks (and may normalise) settings. It must not have side effects.
	Validate func(*T) error
	// Plan renders files. It may read existing files through fs (to merge).
	Plan func(s T, p Paths, fsys FS) (Plan, error)
	// Apply runs after the unit is up (e.g. `tailscale up`). Optional.
	Apply func(ctx context.Context, a ApplyArgs[T]) error
	// Teardown runs before the unit is stopped when going enabled→disabled. Optional.
	Teardown func(ctx context.Context, env Env, prev T) error
	// Version is a command printing the version (first line used). Optional.
	Version []string
	// Adopt, if set, is applied to Defaults when the unit already exists and
	// is enabled or running before roomnode has been configured for it.
	Adopt func(ctx context.Context, env Env, s T) T
	// Choices, if set, fills in choices detected on the device (USB ports,
	// serial adapters) each time the form is shown. Keys are field keys,
	// or "table.column" for a table column.
	Choices func(cur T) map[string][]config.Option
	// Redact hides secrets in Get; KeepSecrets restores them on Set when the
	// incoming value still holds the Redacted placeholder.
	Redact      func(T) T
	KeepSecrets func(next *T, prev T)
	// Extra adds add-on-specific live status. Optional.
	Extra func(ctx context.Context, env Env, s T) any
	// Release names a pinned download in Releases (e.g. "companion"). When
	// the add-on is enabled, Apply asks Env.Installer to install it; the
	// unit runs it from BaseDir/<name>/current.
	Release string
	// Choice, if set, points at the settings' ReleaseChoice, so a save
	// that changes the channel drops a build left over from the old one.
	Choice func(*T) *ReleaseChoice
	// Want picks the build of Release to install (ReleaseChoice); nil is
	// the pinned release.
	Want func(T) ReleaseChoice
	// Excludes are add-ons that can't be on at the same time as this one;
	// ExcludeMsg says why. Checked by ValidateDoc before anything changes.
	Excludes   []string
	ExcludeMsg string
}

// AutoUpdate installs the newest build of the add-on's Bitfocus channel if
// it is on and its settings follow that channel with automatic updates on
// (ReleaseChoice.Follows). The installer restarts the add-on when a newer
// build is in. roomnoded calls it overnight.
func (a *Addon[T]) AutoUpdate(ctx context.Context) error {
	if a.spec.Release == "" || a.spec.Want == nil {
		return nil
	}
	a.mu.Lock()
	s := a.cur
	a.mu.Unlock()
	if !s.IsEnabled() {
		return nil
	}
	c := a.spec.Want(s)
	if !c.Follows() {
		return nil
	}
	w := c.Want()
	w.Upgrade = true
	return a.env.Installer.Install(ctx, a.spec.Release, w)
}

// Redacted replaces secrets in Get output. Sending it back in Set keeps the
// stored secret.
const Redacted = "********"

// Status is what Addon.Status returns.
type Status struct {
	Enabled bool      `json:"enabled"`
	Unit    string    `json:"unit"`
	State   UnitState `json:"state"`
	Version string    `json:"version,omitempty"`
	Adopted bool      `json:"adopted,omitempty"` // unit existed before roomnode managed it
	Applied bool      `json:"applied"`           // settings have been applied since start
	Error   string    `json:"error,omitempty"`
	Extra   any       `json:"extra,omitempty"`
	// Action, when set, is a link the dashboard shows as a button, such as
	// a Tailscale login link.
	Action *Action `json:"action,omitempty"`
	// Download is the install of a downloaded add-on's program.
	Download *InstallStatus `json:"download,omitempty"`
	// Blocked says why the add-on can't be turned on now (another add-on
	// that excludes it is on).
	Blocked string `json:"blocked,omitempty"`
}

// Action is a link for the user to follow to finish setting up an add-on.
type Action struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// StatusAction lets the dashboard find the action without knowing add-ons.
func (s Status) StatusAction() (label, url string) {
	if s.Action == nil {
		return "", ""
	}
	return s.Action.Label, s.Action.URL
}

// Addon is a generic add-on implementing config.Section and config.Schema.
type Addon[T Settings] struct {
	spec Spec[T]
	env  Env
	// peer reports whether another add-on is enabled (see SetPeers).
	peer func(name string) (title string, enabled bool)

	setMu   sync.Mutex // serialises Set; held while applying
	mu      sync.Mutex // guards the fields below; never held while applying
	cur     T
	applied bool
	adopted bool
	lastErr error
	version string
}

var (
	_ config.Section = (*Addon[Base])(nil)
	_ config.Schema  = (*Addon[Base])(nil)
)

// New builds an Addon from a spec.
func New[T Settings](spec Spec[T], env Env) *Addon[T] {
	a := &Addon[T]{spec: spec, env: env.withDefaults()}
	a.cur = clone(spec.Defaults)
	return a
}

func (a *Addon[T]) Name() string  { return a.spec.Name }
func (a *Addon[T]) Title() string { return a.spec.Title }

// Summary says in one line what the add-on does.
func (a *Addon[T]) Summary() string { return a.spec.Summary }
func (a *Addon[T]) Fields() []config.Field {
	if a.spec.Choices == nil {
		return a.spec.Fields
	}
	a.mu.Lock()
	cur := clone(a.cur)
	a.mu.Unlock()
	ch := a.spec.Choices(cur)
	out := make([]config.Field, len(a.spec.Fields))
	for i, f := range a.spec.Fields {
		if c, ok := ch[f.Key]; ok {
			f.Choices = c
		}
		if len(f.Columns) > 0 {
			cols := make([]config.Field, len(f.Columns))
			for j, c := range f.Columns {
				if o, ok := ch[f.Key+"."+c.Key]; ok {
					c.Choices = o
				}
				cols[j] = c
			}
			f.Columns = cols
		}
		out[i] = f
	}
	return out
}
func (a *Addon[T]) paths() Paths {
	return Paths{Dir: path.Join(a.env.BaseDir, a.spec.Name), UnitDir: a.env.UnitDir}
}
func dropInPath(unitDir, unit string) string { return path.Join(unitDir, unit+".d", "roomnode.conf") }

// Settings returns a copy of the current (unredacted) settings.
func (a *Addon[T]) Settings() T {
	a.mu.Lock()
	defer a.mu.Unlock()
	return clone(a.cur)
}

// Get implements config.Section. It returns the real settings, secrets
// included, because the config store persists what Get returns. Dashboards
// should show Public() (or mask "password" fields) instead.
func (a *Addon[T]) Get() any { return a.Settings() }

// Public returns the settings with secrets replaced by Redacted. Posting
// Redacted back to Set keeps the stored secret.
func (a *Addon[T]) Public() any {
	s := a.Settings()
	if a.spec.Redact != nil {
		s = a.spec.Redact(s)
	}
	return s
}

// Adopt inspects the add-on's unit before any settings are loaded. If the
// unit already exists and is enabled or running (e.g. a hand-installed
// beszel-agent.service), the defaults become "enabled" per Spec.Adopt so that
// roomnode reports it truthfully and does not stop it. Nothing is changed
// on the system. Call it before loading stored settings.
func (a *Addon[T]) Adopt(ctx context.Context) {
	if a.spec.Adopt == nil {
		return
	}
	st, err := a.env.Services.State(ctx, a.spec.Unit)
	if err != nil || st.LoadState != "loaded" {
		return
	}
	if st.UnitFileState == "enabled" || st.Active() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if !a.applied {
			// Read the existing setup in (e.g. Satellite's server address)
			// so stored settings that lack it don't blank it out.
			imp := a.spec.Adopt(ctx, a.env, a.cur)
			a.cur, a.spec.Defaults = imp, imp
			a.adopted = true
		}
	}
}

// Set implements config.Section. Invalid input is rejected before anything
// changes; applying the same value twice is a no-op.
func (a *Addon[T]) Set(raw json.RawMessage) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	return a.SetContext(ctx, raw)
}

// SetContext is Set with a caller-supplied context.
//
// Applying can take minutes (systemctl, downloads start). Only one Set runs
// at a time, but Get, Status and Settings don't wait for it: they see the
// previous settings until it is done.
func (a *Addon[T]) SetContext(ctx context.Context, raw json.RawMessage) error {
	a.setMu.Lock()
	defer a.setMu.Unlock()

	a.mu.Lock()
	prev, applied, lastErr := clone(a.cur), a.applied, a.lastErr
	a.mu.Unlock()

	next, plan, err := a.prepare(raw, prev)
	if err != nil {
		return err
	}
	if applied && lastErr == nil && reflect.DeepEqual(next, prev) {
		return nil
	}
	err = a.apply(ctx, prev, !applied, next, plan)
	a.mu.Lock()
	a.cur, a.applied, a.lastErr = next, true, err
	a.mu.Unlock()
	if err != nil {
		return fmt.Errorf("%s: %w", a.spec.Name, err)
	}
	return nil
}

// prepare decodes raw onto prev, validates and plans it, without side effects.
func (a *Addon[T]) prepare(raw json.RawMessage, prev T) (T, Plan, error) {
	next := clone(prev)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&next); err != nil {
		return next, Plan{}, fmt.Errorf("%s: invalid settings: %w", a.spec.Name, err)
	}
	if a.spec.KeepSecrets != nil {
		a.spec.KeepSecrets(&next, prev)
	}
	if a.spec.Choice != nil {
		n := a.spec.Choice(&next)
		n.normalize()
		n.carry(*a.spec.Choice(&prev))
	}
	if a.spec.Validate != nil {
		if err := a.spec.Validate(&next); err != nil {
			return next, Plan{}, fmt.Errorf("%s: %w", a.spec.Name, err)
		}
	}
	var plan Plan
	if a.spec.Plan != nil {
		var err error
		if plan, err = a.spec.Plan(next, a.paths(), a.env.FS); err != nil {
			return next, Plan{}, fmt.Errorf("%s: %w", a.spec.Name, err)
		}
	}
	return next, plan, nil
}

// SetPeers lets the add-on look up whether another add-on is on, for
// Excludes. All wires it up.
func (a *Addon[T]) SetPeers(peer func(name string) (title string, enabled bool)) {
	a.mu.Lock()
	a.peer = peer
	a.mu.Unlock()
}

// enabledIn reports whether raw, decoded onto the add-on's current
// settings, leaves it enabled.
func (a *Addon[T]) enabledIn(raw json.RawMessage) bool {
	s := a.Settings()
	if raw != nil {
		_ = json.Unmarshal(raw, &s) // invalid input is reported by Set
	}
	return s.IsEnabled()
}

// enabledInSection is implemented by every Addon.
type enabledInSection interface {
	EnabledIn(raw json.RawMessage) (title string, on bool)
}

// ValidateDoc implements store.DocValidator. next returns a section's
// incoming value (nil if it isn't changing) and section looks one up; the
// add-on refuses to end up on alongside an add-on it excludes, so a
// dashboard save or a fleet import that would turn both on fails before
// anything is applied.
func (a *Addon[T]) ValidateDoc(next func(name string) json.RawMessage, section func(name string) (config.Section, bool)) error {
	if len(a.spec.Excludes) == 0 || !a.enabledIn(next(a.spec.Name)) {
		return nil
	}
	for _, o := range a.spec.Excludes {
		sec, ok := section(o)
		if !ok {
			continue
		}
		e, ok := sec.(enabledInSection)
		if !ok {
			continue
		}
		if title, on := e.EnabledIn(next(o)); on {
			return fmt.Errorf("%s can't be turned on while %s is on. %s", a.spec.Title, title, a.spec.ExcludeMsg)
		}
	}
	return nil
}

// EnabledIn reports the add-on's title and whether raw (decoded onto its
// current settings; nil for no change) leaves it enabled.
func (a *Addon[T]) EnabledIn(raw json.RawMessage) (string, bool) {
	return a.spec.Title, a.enabledIn(raw)
}

func (a *Addon[T]) apply(ctx context.Context, prev T, first bool, next T, plan Plan) error {
	env, svc, unit := a.env, a.env.Services, a.spec.Unit

	if !next.IsEnabled() {
		var errs []error
		if a.spec.Teardown != nil && prev.IsEnabled() && !first {
			errs = append(errs, a.spec.Teardown(ctx, env, prev))
		}
		// A unit that isn't installed is already "off".
		if st, err := svc.State(ctx, unit); err != nil || st.LoadState != "not-found" {
			if a.spec.GeneratedUnit {
				errs = append(errs, svc.Stop(ctx, unit))
			} else {
				errs = append(errs, svc.Disable(ctx, unit))
			}
		}
		// Remove our drop-ins and generated units so adopted/packaged
		// units revert to their own configuration.
		removed := false
		dropIns := map[string]bool{unit: true}
		for u := range plan.DropIns {
			dropIns[u] = true
		}
		for u := range dropIns {
			p := dropInPath(env.UnitDir, u)
			if _, err := env.FS.ReadFile(p); err == nil {
				errs = append(errs, env.FS.Remove(p))
				removed = true
			}
		}
		for u := range plan.Units {
			p := path.Join(env.UnitDir, u)
			if _, err := env.FS.ReadFile(p); err == nil {
				errs = append(errs, env.FS.Remove(p))
				removed = true
			}
		}
		if removed {
			errs = append(errs, svc.DaemonReload(ctx))
		}
		return errors.Join(errs...)
	}

	changed := false
	for _, f := range plan.Files {
		c, err := writeIfChanged(env.FS, f)
		if err != nil {
			return err
		}
		changed = changed || c
	}
	unitsChanged := false
	for u, body := range plan.Units {
		c, err := writeIfChanged(env.FS, File{Path: path.Join(env.UnitDir, u), Data: []byte(body)})
		if err != nil {
			return err
		}
		unitsChanged = unitsChanged || c
	}
	for u, body := range plan.DropIns {
		c, err := writeIfChanged(env.FS, File{Path: dropInPath(env.UnitDir, u), Data: []byte(body)})
		if err != nil {
			return err
		}
		unitsChanged = unitsChanged || c
	}
	// A drop-in left over from earlier settings (e.g. manage_config turned
	// off) is removed so the unit reverts to its own configuration.
	if _, ours := plan.DropIns[unit]; !ours {
		stale := dropInPath(env.UnitDir, unit)
		if _, err := env.FS.ReadFile(stale); err == nil {
			if err := env.FS.Remove(stale); err != nil {
				return err
			}
			unitsChanged = true
		}
	}
	if unitsChanged {
		if err := svc.DaemonReload(ctx); err != nil {
			return err
		}
	}
	if a.spec.Release != "" {
		// Starts the download if the pinned version isn't installed yet. The
		// unit's ConditionPathExists keeps it from running until then, and
		// the installer starts it when the download is done.
		var w Want
		if a.spec.Want != nil {
			w = a.spec.Want(next).Want()
		}
		if err := env.Installer.Install(ctx, a.spec.Release, w); err != nil {
			return fmt.Errorf("download: %w", err)
		}
	}
	st, err := svc.State(ctx, unit)
	if err != nil {
		return err
	}
	wasActive := st.Active()
	if a.spec.GeneratedUnit {
		if !wasActive {
			err = svc.Start(ctx, unit)
		} else if changed || unitsChanged {
			err = svc.Restart(ctx, unit)
		}
	} else {
		if st.UnitFileState != "enabled" || !wasActive {
			err = svc.Enable(ctx, unit)
		}
		if err == nil && wasActive && (changed || unitsChanged) {
			err = svc.Restart(ctx, unit)
		}
	}
	if err != nil {
		return err
	}
	if a.spec.Apply != nil {
		return a.spec.Apply(ctx, ApplyArgs[T]{
			Env: env, Paths: a.paths(), Next: next, Prev: prev, First: first,
			Changed: changed || unitsChanged || !reflect.DeepEqual(next, prev),
			Self:    a.Settings,
		})
	}
	return nil
}

func writeIfChanged(fsys FS, f File) (bool, error) {
	if old, err := fsys.ReadFile(f.Path); err == nil && bytes.Equal(old, f.Data) {
		return false, nil
	}
	mode := f.Mode
	if mode == 0 {
		mode = 0o644
	}
	if err := fsys.WriteFile(f.Path, f.Data, mode, f.Group); err != nil {
		return false, fmt.Errorf("write %s: %w", f.Path, err)
	}
	return true, nil
}

// Status implements config.Section.
func (a *Addon[T]) Status() any {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	a.mu.Lock()
	s := clone(a.cur)
	out := Status{Enabled: s.IsEnabled(), Unit: a.spec.Unit, Adopted: a.adopted, Applied: a.applied}
	if a.lastErr != nil {
		out.Error = a.lastErr.Error()
	}
	ver := a.version
	peer := a.peer
	a.mu.Unlock()

	if !out.Enabled && peer != nil {
		for _, o := range a.spec.Excludes {
			if title, on := peer(o); on {
				out.Blocked = fmt.Sprintf("%s is on. %s", title, a.spec.ExcludeMsg)
			}
		}
	}
	if a.spec.Release != "" && out.Enabled {
		if d, err := a.env.Installer.InstallStatus(ctx, a.spec.Release); err == nil {
			out.Download = &d
			if d.Installed != "" {
				ver = d.Installed
			}
		}
	}
	if st, err := a.env.Services.State(ctx, a.spec.Unit); err == nil {
		out.State = st
	} else if out.Error == "" {
		out.Error = err.Error()
	}
	if ver == "" && len(a.spec.Version) > 0 {
		if b, err := a.env.Run.Run(ctx, a.spec.Version[0], a.spec.Version[1:]...); err == nil {
			ver = firstLine(string(b))
			a.mu.Lock()
			a.version = ver
			a.mu.Unlock()
		}
	}
	out.Version = ver
	if a.spec.Extra != nil && out.State.Active() {
		out.Extra = a.spec.Extra(ctx, a.env, s)
		if x, ok := out.Extra.(interface{ action() *Action }); ok {
			out.Action = x.action()
		}
	}
	return out
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// clone deep-copies settings via JSON so slices are never shared.
func clone[T any](v T) T {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	return out
}

// StringList is a []string that also accepts a newline- or comma-separated
// string, so dashboard "text" fields work.
type StringList []string

// UnmarshalJSON implements json.Unmarshaler.
func (l *StringList) UnmarshalJSON(b []byte) error {
	var arr []string
	if err := json.Unmarshal(b, &arr); err == nil {
		*l = cleanList(arr)
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("want a list of strings or a newline-separated string")
	}
	*l = cleanList(strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == ',' }))
	return nil
}

func cleanList(in []string) StringList {
	out := StringList{}
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// webPage is an Extra for an add-on with its own web page on this device:
// Port is where it listens. Its action is a port-only link (":9999/") that
// the dashboard completes with the host name the browser used.
type webPage struct {
	Label string `json:"-"`
	Port  int    `json:"web_port"`
}

func (w webPage) action() *Action {
	return &Action{Label: w.Label, URL: ":" + strconv.Itoa(w.Port) + "/"}
}
