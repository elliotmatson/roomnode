package audio

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

// frames writes n stereo frames of the given left and right samples.
func frames(w io.Writer, n int, l, r int16) error {
	b := make([]byte, 4*n)
	for i := 0; i < n; i++ {
		binary.LittleEndian.PutUint16(b[4*i:], uint16(l))
		binary.LittleEndian.PutUint16(b[4*i+2:], uint16(r))
	}
	_, err := w.Write(b)
	return err
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestMeter(t *testing.T) {
	oldIdle, oldWindow := meterIdle, meterWindow
	meterIdle, meterWindow = 300*time.Millisecond, 100
	t.Cleanup(func() { meterIdle, meterWindow = oldIdle, oldWindow })

	var starts, stops atomic.Int32
	pr, pw := io.Pipe()
	m := &Meter{Capture: func(ctx context.Context) (io.ReadCloser, func() error, error) {
		starts.Add(1)
		go func() { <-ctx.Done(); pr.CloseWithError(ctx.Err()) }()
		return pr, func() error { stops.Add(1); return nil }, nil
	}}

	if l := m.Level(); l.Live || l.Left != Floor {
		t.Errorf("before samples: %+v", l)
	}
	// Left at half scale (-6 dB), right silent; then a full-scale peak.
	go func() {
		frames(pw, 99, 16384, 0)
		frames(pw, 1, -32768, 3)
	}()
	waitFor(t, "a level", func() bool { return m.Level().Live })
	l := m.Level()
	if l.Left != 0 || l.Right != Floor {
		t.Errorf("level %+v, want left 0, right %v", l, Floor)
	}
	go frames(pw, 100, 16384, 328)
	waitFor(t, "the next window", func() bool { return m.Level().Left == -6 })
	if l := m.Level(); l.Right != -40 {
		t.Errorf("right %v, want -40", l.Right)
	}

	// Nobody asks: the capture stops, and is waited for.
	waitFor(t, "the capture to stop", func() bool { return stops.Load() == 1 })
	if starts.Load() != 1 {
		t.Errorf("started %d times", starts.Load())
	}
}

func TestMeterError(t *testing.T) {
	m := &Meter{Capture: func(context.Context) (io.ReadCloser, func() error, error) {
		return nil, nil, errors.New("pw-record: no PipeWire")
	}}
	m.Level()
	waitFor(t, "the error", func() bool { return m.Level().Error != "" })
	if l := m.Level(); l.Live || l.Error != "pw-record: no PipeWire" {
		t.Errorf("%+v", l)
	}
}

func TestDBFS(t *testing.T) {
	for peak, want := range map[int]float64{0: Floor, 1: Floor, 32768: 0, 16384: -6, 3277: -20} {
		if got := dBFS(peak); got != want {
			t.Errorf("dBFS(%d) = %v, want %v", peak, got, want)
		}
	}
}

func TestMeterRecent(t *testing.T) {
	oldIdle, oldWindow := meterIdle, meterWindow
	meterIdle, meterWindow = 50*time.Millisecond, 100
	t.Cleanup(func() { meterIdle, meterWindow = oldIdle, oldWindow })

	var stops atomic.Int32
	pr, pw := io.Pipe()
	m := &Meter{Capture: func(ctx context.Context) (io.ReadCloser, func() error, error) {
		go func() { <-ctx.Done(); pr.CloseWithError(ctx.Err()) }()
		return pr, func() error { stops.Add(1); return nil }, nil
	}}
	if _, ok := m.Recent(30*time.Second, 400*time.Millisecond); ok {
		t.Error("a peak before any samples")
	}
	go func() {
		frames(pw, 100, 3277, 0)  // -20 dB
		frames(pw, 100, 16384, 0) // -6 dB
		frames(pw, 100, 328, 0)   // -40 dB
	}()
	waitFor(t, "a peak", func() bool { p, ok := m.Recent(30*time.Second, 400*time.Millisecond); return ok && p == -6 })
	// Kept running past meterIdle, until keep runs out.
	time.Sleep(200 * time.Millisecond)
	if stops.Load() != 0 {
		t.Error("stopped while kept")
	}
	waitFor(t, "the capture to stop", func() bool { return stops.Load() == 1 })
	if p, ok := m.Recent(0, 0); ok {
		t.Errorf("an empty window gave %v", p)
	}
}
