// Package screen takes small screenshots of what the TV shows, with grim
// against the sway session, for the dashboard's live preview (and, later,
// the orchestrator).
//
//	c := &screen.Capturer{}
//	jpeg, err := c.Capture(ctx)
//
// Captures are scaled down (about 960 pixels wide) and cached for a couple
// of seconds, so several viewers polling at once cost one grim run.
package screen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/sway"
)

// Capturer takes screenshots. The zero value is ready to use.
type Capturer struct {
	// RuntimeDir is the sway session's runtime dir; "" means
	// $XDG_RUNTIME_DIR, else /run/user/<uid>.
	RuntimeDir string
	Width      int           // target width in pixels; default 960
	Quality    int           // JPEG quality 1-100; default 70
	TTL        time.Duration // how long a capture is reused; default 2s
	Grim       string        // grim program; default "grim"

	// Run runs a program with extra environment and returns its stdout
	// (tests replace it). Outputs lists sway outputs (tests replace it).
	Run     func(ctx context.Context, env []string, name string, args ...string) ([]byte, error)
	Outputs func(runtimeDir string) ([]sway.Output, error)

	mu   sync.Mutex
	last []byte
	at   time.Time
	err  error
}

// ErrNoScreen is returned when there is no sway session to capture.
var ErrNoScreen = errors.New("screen: no display session")

// Capture returns a JPEG of the screen. It is safe for concurrent use;
// callers within TTL of a capture get the same picture (or error).
func (c *Capturer) Capture(ctx context.Context) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ttl := c.TTL
	if ttl == 0 {
		ttl = 2 * time.Second
	}
	if !c.at.IsZero() && time.Since(c.at) < ttl {
		return c.last, c.err
	}
	c.last, c.err = c.capture(ctx)
	c.at = time.Now()
	return c.last, c.err
}

func (c *Capturer) capture(ctx context.Context) ([]byte, error) {
	dir := c.runtimeDir()
	env := sessionEnv(dir)
	if env == nil {
		return nil, ErrNoScreen
	}
	width, quality := c.Width, c.Quality
	if width <= 0 {
		width = 960
	}
	if quality <= 0 || quality > 100 {
		quality = 70
	}
	args := []string{"-t", "jpeg", "-q", strconv.Itoa(quality)}
	outputs := c.Outputs
	if outputs == nil {
		outputs = swayOutputs
	}
	scale := 0.5
	if outs, err := outputs(dir); err == nil {
		for _, o := range outs {
			if !o.Active || o.CurrentMode.Width == 0 {
				continue
			}
			w := o.CurrentMode.Width
			if strings.Contains(o.Transform, "90") || strings.Contains(o.Transform, "270") {
				w = o.CurrentMode.Height
			}
			scale = float64(width) / float64(w)
			args = append(args, "-o", o.Name)
			break
		}
	}
	if scale > 1 {
		scale = 1
	}
	args = append(args, "-s", strconv.FormatFloat(scale, 'f', 3, 64), "-")
	grim := c.Grim
	if grim == "" {
		grim = "grim"
	}
	run := c.Run
	if run == nil {
		run = runCmd
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := run(ctx, env, grim, args...)
	if err != nil {
		return nil, fmt.Errorf("screen: %w", err)
	}
	if len(out) < 3 || out[0] != 0xff || out[1] != 0xd8 {
		return nil, errors.New("screen: grim did not return a JPEG")
	}
	return out, nil
}

func (c *Capturer) runtimeDir() string {
	if c.RuntimeDir != "" {
		return c.RuntimeDir
	}
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return d
	}
	return fmt.Sprintf("/run/user/%d", os.Getuid())
}

// sessionEnv finds the Wayland display and sway socket in dir, like
// internal/sway does; nil if there is no Wayland session there.
func sessionEnv(dir string) []string {
	wd := os.Getenv("WAYLAND_DISPLAY")
	if wd == "" {
		m, _ := filepath.Glob(filepath.Join(dir, "wayland-*"))
		for _, p := range m {
			if !strings.HasSuffix(p, ".lock") {
				wd = filepath.Base(p)
				break
			}
		}
	}
	if wd == "" {
		return nil
	}
	env := []string{"XDG_RUNTIME_DIR=" + dir, "WAYLAND_DISPLAY=" + wd}
	if p, err := sway.SocketPath(dir); err == nil {
		env = append(env, "SWAYSOCK="+p)
	}
	return env
}

func swayOutputs(dir string) ([]sway.Output, error) {
	p, err := sway.SocketPath(dir)
	if err != nil {
		return nil, err
	}
	cl, err := sway.Dial(p)
	if err != nil {
		return nil, err
	}
	defer cl.Close()
	return cl.Outputs()
}

func runCmd(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%s: %w: %s", name, err, msg)
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}
