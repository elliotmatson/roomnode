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
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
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
}

// ErrNoScreen is returned when there is nothing to capture: no sway
// session, or sway reports no active output (no TV plugged in or on).
// It is returned as is, not wrapped, so its text stays exactly
// "no screen connected" for callers that match on it.
var ErrNoScreen = errors.New("no screen connected")

// Capture returns a JPEG of the screen. It is safe for concurrent use;
// callers within TTL of a capture get the same picture. Errors are not
// cached: one caller's cancelled request or a TV just plugged in must not
// show as an error to the next viewer.
func (c *Capturer) Capture(ctx context.Context) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ttl := c.TTL
	if ttl == 0 {
		ttl = 2 * time.Second
	}
	if !c.at.IsZero() && time.Since(c.at) < ttl {
		return c.last, nil
	}
	b, err := c.capture(ctx)
	if err != nil {
		return nil, err
	}
	c.last, c.at = b, time.Now()
	return b, nil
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
	// grim writes raw PPM and Go encodes the JPEG: Debian's grim is built
	// without JPEG support, and PPM is the cheapest format for grim anyway.
	args := []string{"-t", "ppm"}
	outputs := c.Outputs
	if outputs == nil {
		outputs = swayOutputs
	}
	scale := 0.5
	if outs, err := outputs(dir); err == nil {
		found := false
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
			found = true
			break
		}
		if !found {
			return nil, ErrNoScreen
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
	img, err := decodePPM(out)
	if err != nil {
		return nil, fmt.Errorf("screen: %w", err)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("screen: %w", err)
	}
	return buf.Bytes(), nil
}

// decodePPM reads a binary (P6, 8-bit) PPM image, as grim -t ppm writes.
func decodePPM(b []byte) (image.Image, error) {
	r := bufio.NewReader(bytes.NewReader(b))
	magic, err := ppmToken(r)
	if err != nil || magic != "P6" {
		return nil, errors.New("grim did not return a PPM image")
	}
	var n [3]int // width, height, maxval
	for i := range n {
		tok, err := ppmToken(r)
		if err != nil {
			return nil, errors.New("bad PPM header")
		}
		if n[i], err = strconv.Atoi(tok); err != nil || n[i] <= 0 {
			return nil, errors.New("bad PPM header")
		}
	}
	w, h, maxval := n[0], n[1], n[2]
	if maxval != 255 || w > 16384 || h > 16384 {
		return nil, errors.New("unsupported PPM image")
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	px := make([]byte, 3*w)
	for y := 0; y < h; y++ {
		if _, err := io.ReadFull(r, px); err != nil {
			return nil, errors.New("short PPM image")
		}
		row := img.Pix[y*img.Stride:]
		for x := 0; x < w; x++ {
			row[4*x], row[4*x+1], row[4*x+2], row[4*x+3] = px[3*x], px[3*x+1], px[3*x+2], 0xff
		}
	}
	return img, nil
}

// ppmToken reads one whitespace-separated header token, skipping
// comments, and consumes the single whitespace byte after it.
func ppmToken(r *bufio.Reader) (string, error) {
	var tok []byte
	for {
		c, err := r.ReadByte()
		if err != nil {
			return "", err
		}
		switch {
		case c == '#' && len(tok) == 0:
			if _, err := r.ReadString('\n'); err != nil {
				return "", err
			}
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if len(tok) > 0 {
				return string(tok), nil
			}
		default:
			tok = append(tok, c)
			if len(tok) > 16 {
				return "", errors.New("bad PPM header")
			}
		}
	}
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
