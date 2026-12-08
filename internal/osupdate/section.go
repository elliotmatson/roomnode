package osupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	return []config.Field{{Key: "channel", Label: "Update channel", Type: "select", Required: true,
		Choices: []config.Option{{Value: Stable, Label: "Stable releases"}, {Value: Beta, Label: "Beta (test versions too)"}},
		Help:    "Beta also offers test versions before they are released. You can go back to a stable version below at any time."}}
}

func (m *Manager) Get() any {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.set
	if s.Channel == "" {
		s.Channel = Stable
	}
	return s
}

func (m *Manager) Set(raw json.RawMessage) error {
	var s Settings
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	if s.Channel == "" {
		s.Channel = Stable
	}
	if s.Channel != Stable && s.Channel != Beta {
		return fmt.Errorf("unknown update channel %q", s.Channel)
	}
	m.mu.Lock()
	m.set = s
	m.mu.Unlock()
	return nil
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
}

// Info lists the releases on the channel and the update in progress.
func (m *Manager) Info(ctx context.Context, refresh bool) Info {
	in := Info{Current: m.Current, Channel: m.Channel(), CanUpdate: m.Inst != nil && m.Releases != nil && m.Releases.Target != ""}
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
