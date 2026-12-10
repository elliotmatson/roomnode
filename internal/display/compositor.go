package display

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/sway"
)

// Window is a toplevel on screen.
type Window struct {
	ID    int64
	PID   int
	AppID string
}

// Compositor is what the Manager needs from sway. Tests use a fake.
type Compositor interface {
	Run(cmd string) error
	Windows() ([]Window, error)
	Outputs() ([]sway.Output, error)
	// Watch calls changed whenever windows or outputs change, until ctx
	// is done, reconnecting as needed.
	Watch(ctx context.Context, changed func())
}

// Sway is the real Compositor. It (re)connects lazily so roomnoded can
// start before sway does.
type Sway struct {
	RuntimeDir string // e.g. /run/user/1000; "" = $XDG_RUNTIME_DIR
	Log        *slog.Logger
	// Repaint, if set, makes sway draw a new frame. It runs after every
	// command that sets an opacity: sway 1.10 doesn't draw a borderless
	// window's new opacity until the window draws again (issue #1).
	Repaint func() error

	mu        sync.Mutex
	c         *sway.Client
	repainted bool // Repaint has worked (to log its first failure once)
	warned    bool
}

func (s *Sway) client() (*sway.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c != nil {
		return s.c, nil
	}
	p, err := sway.SocketPath(s.RuntimeDir)
	if err != nil {
		return nil, err
	}
	c, err := sway.Dial(p)
	if err != nil {
		return nil, err
	}
	s.c = c
	return c, nil
}

func (s *Sway) drop(c *sway.Client) {
	s.mu.Lock()
	if s.c == c {
		s.c.Close()
		s.c = nil
	}
	s.mu.Unlock()
}

// do runs f with a client, reconnecting once if the connection broke.
func (s *Sway) do(f func(*sway.Client) error) error {
	var err error
	for range 2 {
		var c *sway.Client
		if c, err = s.client(); err != nil {
			return err
		}
		if err = f(c); err == nil || !strings.HasPrefix(err.Error(), "sway ipc:") {
			return err
		}
		s.drop(c) // transport error: reconnect and retry
	}
	return err
}

// Run implements Compositor.
func (s *Sway) Run(cmd string) error {
	err := s.do(func(c *sway.Client) error { return c.Run(cmd) })
	if s.Repaint != nil && strings.Contains(cmd, " opacity ") {
		s.repaint()
	}
	return err
}

// repaint runs s.Repaint, logging a failure once per run of failures.
func (s *Sway) repaint() {
	err := s.Repaint()
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case err == nil:
		s.repainted, s.warned = true, false
	case !s.warned && s.Log != nil:
		s.warned = true
		s.Log.Warn("can't make sway repaint; fades may not show", "err", err, "worked_before", s.repainted)
	}
}

// Windows implements Compositor.
func (s *Sway) Windows() ([]Window, error) {
	var out []Window
	err := s.do(func(c *sway.Client) error {
		t, err := c.Tree()
		if err != nil {
			return err
		}
		out = out[:0]
		for _, n := range t.Windows() {
			out = append(out, Window{ID: n.ID, PID: n.PID, AppID: n.AppID})
		}
		return nil
	})
	return out, err
}

// Outputs implements Compositor.
func (s *Sway) Outputs() ([]sway.Output, error) {
	var out []sway.Output
	err := s.do(func(c *sway.Client) (err error) { out, err = c.Outputs(); return })
	return out, err
}

// Watch implements Compositor.
func (s *Sway) Watch(ctx context.Context, changed func()) {
	log := s.Log
	if log == nil {
		log = slog.Default()
	}
	for ctx.Err() == nil {
		p, err := sway.SocketPath(s.RuntimeDir)
		var ch <-chan sway.Event
		if err == nil {
			ch, err = sway.SubscribeEvents(ctx, p, "window", "output")
		}
		if err != nil {
			log.Debug("sway not available yet", "err", err)
		} else {
			log.Info("connected to sway", "socket", p)
			changed() // (re)connected: re-apply layout
			for ev := range ch {
				if ev.Type == sway.EventWindow && ev.Change != "new" && ev.Change != "close" {
					continue // focus/title churn
				}
				changed()
			}
			log.Warn("sway event stream ended")
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

// defaultRuntimeDir is $XDG_RUNTIME_DIR, else /run/user/<uid> (roomnoded
// runs as a system service as the same user as the sway session).
func defaultRuntimeDir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return d
	}
	return fmt.Sprintf("/run/user/%d", os.Getuid())
}

// SessionEnv returns the environment players need to reach the Wayland
// session in runtimeDir (XDG_RUNTIME_DIR, WAYLAND_DISPLAY, SWAYSOCK).
func SessionEnv(runtimeDir string) []string {
	if runtimeDir == "" {
		runtimeDir = defaultRuntimeDir()
	}
	env := []string{"XDG_RUNTIME_DIR=" + runtimeDir}
	if _, err := os.Stat(filepath.Join(runtimeDir, "bus")); err == nil {
		env = append(env, "DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(runtimeDir, "bus"))
	}
	wd := os.Getenv("WAYLAND_DISPLAY")
	if wd == "" {
		m, _ := filepath.Glob(filepath.Join(runtimeDir, "wayland-*"))
		for _, p := range m {
			if !strings.HasSuffix(p, ".lock") {
				wd = filepath.Base(p)
				break
			}
		}
	}
	if wd == "" {
		wd = "wayland-1"
	}
	env = append(env, "WAYLAND_DISPLAY="+wd)
	if p, err := sway.SocketPath(runtimeDir); err == nil {
		env = append(env, "SWAYSOCK="+p)
	}
	return env
}
