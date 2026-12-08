package screen

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/sway"
)

func TestCapture(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("SWAYSOCK", "")
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "wayland-1"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "wayland-1.lock"), nil, 0o600)

	var (
		mu    sync.Mutex
		calls [][]string
		env   []string
	)
	c := &Capturer{
		RuntimeDir: dir, TTL: time.Hour,
		Outputs: func(string) ([]sway.Output, error) {
			return []sway.Output{
				{Name: "HDMI-A-2", Active: false},
				{Name: "HDMI-A-1", Active: true, Transform: "normal", CurrentMode: sway.Mode{Width: 3840, Height: 2160}},
			}, nil
		},
		Run: func(_ context.Context, e []string, name string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, append([]string{name}, args...))
			env = e
			return []byte("\xff\xd8jpeg"), nil
		},
	}
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, err := c.Capture(context.Background())
			if err != nil || string(b) != "\xff\xd8jpeg" {
				t.Errorf("capture: %q %v", b, err)
			}
		}()
	}
	wg.Wait()
	if len(calls) != 1 {
		t.Fatalf("grim ran %d times, want 1 (cached)", len(calls))
	}
	if got := strings.Join(calls[0], " "); got != "grim -t jpeg -q 70 -o HDMI-A-1 -s 0.250 -" {
		t.Fatalf("args = %s", got)
	}
	if !contains(env, "WAYLAND_DISPLAY=wayland-1") || !contains(env, "XDG_RUNTIME_DIR="+dir) {
		t.Fatalf("env = %v", env)
	}

	// Portrait output: width comes from the height; errors are reported.
	c2 := &Capturer{RuntimeDir: dir, Width: 540,
		Outputs: func(string) ([]sway.Output, error) {
			return []sway.Output{{Name: "DP-1", Active: true, Transform: "90", CurrentMode: sway.Mode{Width: 1920, Height: 1080}}}, nil
		},
		Run: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
			if strings.Join(args, " ") != "-t jpeg -q 70 -o DP-1 -s 0.500 -" {
				t.Errorf("args = %v", args)
			}
			return nil, errors.New("boom")
		},
	}
	if _, err := c2.Capture(context.Background()); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
}

func TestNoSession(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "")
	c := &Capturer{RuntimeDir: t.TempDir(), Run: func(context.Context, []string, string, ...string) ([]byte, error) {
		t.Fatal("grim run without a session")
		return nil, nil
	}}
	if _, err := c.Capture(context.Background()); !errors.Is(err, ErrNoScreen) {
		t.Fatalf("err = %v", err)
	}
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}
