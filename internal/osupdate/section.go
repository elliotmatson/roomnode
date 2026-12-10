package osupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
)

// Installer runs the update job as root (the helper client).
type Installer interface {
	StartUpdate(ctx context.Context, r Request) error
	UpdateStatus(ctx context.Context) (Status, error)
	Reboot(ctx context.Context) error
}

// Settings is the "updates" config section.
type Settings struct {
	Channel string `json:"channel"` // stable or beta
	// Auto installs the newest version on the channel by itself, during
	// the hour AutoHour (0-23, the device's time zone). Default: on, 3 AM.
	Auto     *bool `json:"auto"`
	AutoHour *int  `json:"auto_hour"`
}

// DefaultAutoHour is when automatic updates run unless set otherwise.
const DefaultAutoHour = 3

func (s Settings) normalized() Settings {
	if s.Channel == "" {
		s.Channel = Stable
	}
	if s.Auto == nil {
		on := true
		s.Auto = &on
	}
	if s.AutoHour == nil {
		h := DefaultAutoHour
		s.AutoHour = &h
	}
	return s
}

// Manager is the "updates" section: the channel setting, the release list
// and the update in progress.
type Manager struct {
	Releases *Releases
	Current  string // installed version
	Inst     Installer
	Log      *slog.Logger
	// RebootDelay lets the dashboard show "restarting" before it goes.
	RebootDelay time.Duration
	// Zone is the IANA time zone automatic updates follow ("" is local).
	Zone func() string
	// StateFile remembers versions automatic updates already tried, so a
	// version that failed or rolled back isn't tried every night.
	StateFile string
	Now       func() time.Time
	// OnProgress, if set, is told the update's state at each check while
	// it runs (every few seconds), and once more as it ends: StateFailed,
	// or StateInstalled just before the restart. The display shows it.
	OnProgress func(Status)

	mu       sync.Mutex
	set      Settings
	watching bool
}

var (
	_ config.Section = (*Manager)(nil)
	_ config.Schema  = (*Manager)(nil)
)

func (m *Manager) Name() string  { return "updates" }
func (m *Manager) Title() string { return "Software update" }

func (m *Manager) Fields() []config.Field {
	return []config.Field{
		{Key: "channel", Label: "Update channel", Type: "select", Required: true,
			Choices: []config.Option{{Value: Stable, Label: "Stable"}, {Value: Beta, Label: "Beta"}}},
		{Key: "auto", Label: "Install updates automatically", Type: "bool",
			Help: "Once a day. The device restarts, so the screen is blank for a few minutes."},
		{Key: "auto_hour", Label: "Time", Type: "select", Required: true, ShowIf: "auto=on",
			Choices: hourChoices(), Help: "In this device's time zone. Pick a time the room is empty."},
	}
}

// hourChoices are the hours of the day as clock times, "12:00 AM" to
// "11:00 PM", like a router's or NAS's update schedule.
func hourChoices() []config.Option {
	out := make([]config.Option, 24)
	for h := range 24 {
		out[h] = config.Option{Value: strconv.Itoa(h), Label: time.Date(2000, 1, 1, h, 0, 0, 0, time.UTC).Format("3:04 PM")}
	}
	return out
}

func (m *Manager) Get() any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.set.normalized()
}

func (m *Manager) Set(raw json.RawMessage) error {
	var s Settings
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	s = s.normalized()
	if s.Channel != Stable && s.Channel != Beta {
		return fmt.Errorf("unknown update channel %q", s.Channel)
	}
	if *s.AutoHour < 0 || *s.AutoHour > 23 {
		return errors.New("update hour must be between 0 and 23")
	}
	m.mu.Lock()
	m.set = s
	m.mu.Unlock()
	return nil
}

// Run installs updates automatically when that is on, until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(15 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.autoCheck(ctx)
		}
	}
}

// autoCheck starts an automatic update if one is due now.
func (m *Manager) autoCheck(ctx context.Context) (started string) {
	set := m.Get().(Settings)
	if !*set.Auto || m.Inst == nil || m.Releases == nil || m.Releases.Target == "" {
		return ""
	}
	now := time.Now()
	if m.Now != nil {
		now = m.Now()
	}
	if m.Zone != nil {
		if loc, err := time.LoadLocation(m.Zone()); err == nil {
			now = now.In(loc)
		}
	}
	if now.Hour() != *set.AutoHour {
		return ""
	}
	if st, err := m.Inst.UpdateStatus(ctx); err != nil || st.Busy() || st.State == StateInstalled {
		return ""
	}
	rel, ok, err := m.Releases.Latest(ctx, set.Channel)
	if err != nil || !ok || Compare(rel.Version, m.Current) <= 0 {
		return ""
	}
	if m.triedRecently(rel.Version, now) {
		return ""
	}
	m.remember(rel.Version, now)
	m.log().Info("automatic update", "version", rel.Version, "from", m.Current)
	if err := m.Install(ctx, rel.Version); err != nil {
		m.log().Warn("automatic update not started", "version", rel.Version, "err", err)
		return ""
	}
	return rel.Version
}

type tried struct {
	Version string    `json:"version"`
	At      time.Time `json:"at"`
}

// triedRecently: an automatic attempt at this version in the last week
// (it failed, or the device went back to the old version).
func (m *Manager) triedRecently(v string, now time.Time) bool {
	if m.StateFile == "" {
		return false
	}
	b, err := os.ReadFile(m.StateFile)
	if err != nil {
		return false
	}
	var t tried
	return json.Unmarshal(b, &t) == nil && t.Version == v && now.Sub(t.At) < 7*24*time.Hour
}

func (m *Manager) remember(v string, now time.Time) {
	if m.StateFile == "" {
		return
	}
	b, _ := json.Marshal(tried{Version: v, At: now})
	tmp := m.StateFile + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, m.StateFile)
	}
}

// Channel is the chosen channel.
func (m *Manager) Channel() string { return m.Get().(Settings).Channel }

// Info is what the Device page shows.
type Info struct {
	Current   string    `json:"current"`
	Channel   string    `json:"channel"`
	CanUpdate bool      `json:"can_update"`
	Latest    *Release  `json:"latest,omitempty"`
	Newer     bool      `json:"newer"` // Latest is newer than Current
	Releases  []Release `json:"releases,omitempty"`
	Job       Status    `json:"job"`
	Error     string    `json:"error,omitempty"`
	Auto      bool      `json:"auto"`
	AutoAt    string    `json:"auto_at,omitempty"` // e.g. "3:00 AM"
}

// Info lists the releases on the channel and the update in progress.
func (m *Manager) Info(ctx context.Context, refresh bool) Info {
	set := m.Get().(Settings)
	in := Info{Current: m.Current, Channel: set.Channel, CanUpdate: m.Inst != nil && m.Releases != nil && m.Releases.Target != "",
		Auto: *set.Auto, AutoAt: time.Date(2000, 1, 1, *set.AutoHour, 0, 0, 0, time.UTC).Format("3:04 PM")}
	if m.Inst != nil {
		if st, err := m.Inst.UpdateStatus(ctx); err == nil {
			in.Job = st
		}
	}
	if !in.CanUpdate {
		return in
	}
	rels, err := m.Releases.List(ctx, in.Channel, refresh)
	if err != nil {
		in.Error = err.Error()
		return in
	}
	in.Releases = rels
	if len(rels) > 0 {
		in.Latest = &rels[0]
		in.Newer = Compare(rels[0].Version, m.Current) > 0
	}
	return in
}

func (m *Manager) Status() any {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	in := m.Info(ctx, false)
	in.Releases = nil
	return in
}

// Install downloads and installs version, then restarts the device.
func (m *Manager) Install(ctx context.Context, version string) error {
	if m.Inst == nil || m.Releases == nil {
		return errors.New("this device can't be updated (not installed from a roomnode image)")
	}
	rel, err := m.Releases.Find(ctx, version)
	if err != nil {
		return err
	}
	if err := m.Inst.StartUpdate(ctx, Request{URL: rel.URL, Size: rel.Size, Version: rel.Version}); err != nil {
		return err
	}
	m.log().Info("software update started", "version", rel.Version, "from", m.Current)
	m.watch()
	return nil
}

// InstallURL installs a bundle from any https link (a test build that
// isn't released). RAUC still refuses anything not signed for roomnode.
func (m *Manager) InstallURL(ctx context.Context, link string) error {
	if m.Inst == nil {
		return errors.New("this device can't be updated (not installed from a roomnode image)")
	}
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("the link must start with https://")
	}
	if err := m.Inst.StartUpdate(ctx, Request{URL: u.String(), Version: path.Base(u.Path)}); err != nil {
		return err
	}
	m.log().Info("software update from a link started", "url", u.Redacted(), "from", m.Current)
	m.watch()
	return nil
}

// InstallUploaded installs the bundle the dashboard saved at the upload
// path, then restarts the device.
func (m *Manager) InstallUploaded(ctx context.Context) error {
	if m.Inst == nil {
		return errors.New("this device can't be updated (not installed from a roomnode image)")
	}
	if err := m.Inst.StartUpdate(ctx, Request{File: true, Version: "uploaded file"}); err != nil {
		return err
	}
	m.log().Info("software update from an uploaded file started", "from", m.Current)
	m.watch()
	return nil
}

// watch restarts the device once the install has finished.
func (m *Manager) watch() {
	m.mu.Lock()
	if m.watching {
		m.mu.Unlock()
		return
	}
	m.watching = true
	m.mu.Unlock()
	go func() {
		defer func() { m.mu.Lock(); m.watching = false; m.mu.Unlock() }()
		for i := 0; i < 2*60*60/3; i++ {
			time.Sleep(3 * time.Second)
			st, err := m.Inst.UpdateStatus(context.Background())
			if err == nil && m.OnProgress != nil {
				m.OnProgress(st)
			}
			if err != nil || st.Busy() {
				continue
			}
			if st.State == StateInstalled {
				m.log().Info("software update installed; restarting", "version", st.Version)
				time.Sleep(m.RebootDelay)
				if err := m.Inst.Reboot(context.Background()); err != nil {
					m.log().Error("restart after update failed", "err", err)
				}
			} else if st.State == StateFailed {
				m.log().Warn("software update failed", "err", st.Error)
			}
			return
		}
	}()
}

func (m *Manager) log() *slog.Logger {
	if m.Log == nil {
		return slog.Default()
	}
	return m.Log
}
