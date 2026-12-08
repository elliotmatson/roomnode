package screen

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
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
			return testPPM, nil
		},
	}
	var (
		wg    sync.WaitGroup
		first []byte
	)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, err := c.Capture(context.Background())
			if err != nil {
				t.Errorf("capture: %v", err)
				return
			}
			mu.Lock()
			first = b
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(calls) != 1 {
		t.Fatalf("grim ran %d times, want 1 (cached)", len(calls))
	}
	img, err := jpeg.Decode(bytes.NewReader(first))
	if err != nil || img.Bounds().Dx() != 2 || img.Bounds().Dy() != 1 {
		t.Fatalf("jpeg: %v %v", err, img)
	}
	if got := strings.Join(calls[0], " "); got != "grim -t ppm -o HDMI-A-1 -s 0.250 -" {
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
			if strings.Join(args, " ") != "-t ppm -o DP-1 -s 0.500 -" {
				t.Errorf("args = %v", args)
			}
			return nil, errors.New("boom")
		},
	}
	if _, err := c2.Capture(context.Background()); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	// Errors are not cached: the next capture runs grim again.
	if _, err := c2.Capture(context.Background()); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("second err = %v", err)
	}
}

func TestNoOutputs(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("SWAYSOCK", "")
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "wayland-1"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "wayland-1.lock"), nil, 0o600)
	plugged := false
	runs := 0
	c := &Capturer{RuntimeDir: dir, TTL: time.Hour,
		Outputs: func(string) ([]sway.Output, error) {
			if !plugged {
				return []sway.Output{{Name: "HDMI-A-1", Active: false}}, nil
			}
			return []sway.Output{{Name: "HDMI-A-1", Active: true, CurrentMode: sway.Mode{Width: 1920, Height: 1080}}}, nil
		},
		Run: func(context.Context, []string, string, ...string) ([]byte, error) {
			runs++
			return testPPM, nil
		},
	}
	_, err := c.Capture(context.Background())
	if err != ErrNoScreen || err.Error() != "no screen connected" {
		t.Fatalf("err = %v, want ErrNoScreen as is", err)
	}
	if runs != 0 {
		t.Fatal("grim ran with no output")
	}
	plugged = true
	if _, err := c.Capture(context.Background()); err != nil || runs != 1 {
		t.Fatalf("after plugging in: err=%v runs=%d", err, runs)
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

// testPPM is a 2x1 image (red, blue) with a header comment.
var testPPM = []byte("P6\n# grim\n2 1\n255\n\xff\x00\x00\x00\x00\xff")

func TestDecodePPM(t *testing.T) {
	img, err := decodePPM(testPPM)
	if err != nil {
		t.Fatal(err)
	}
	if r, _, b, _ := img.At(0, 0).RGBA(); r>>8 != 0xff || b != 0 {
		t.Fatalf("pixel 0 = %v", img.At(0, 0))
	}
	if _, _, b, _ := img.At(1, 0).RGBA(); b>>8 != 0xff {
		t.Fatalf("pixel 1 = %v", img.At(1, 0))
	}
	for _, bad := range []string{"", "P3\n1 1\n255\n", "P6\n2 1\n65535\n", "P6\n2 1\n255\n\x00", "\xff\xd8jpeg"} {
		if _, err := decodePPM([]byte(bad)); err == nil {
			t.Errorf("decodePPM(%q) accepted", bad)
		}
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
