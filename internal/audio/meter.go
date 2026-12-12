package audio

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Level is the room's sound level: the peak of each channel over the
// last tenth of a second, as played by the default output.
type Level struct {
	// Left and Right are the peaks in dBFS (0 is full scale); Floor or
	// below is silence.
	Left  float64 `json:"left"`
	Right float64 `json:"right"`
	// Live is false until the first samples arrive, and when they stop.
	Live  bool   `json:"live"`
	Error string `json:"error,omitempty"`
}

// Floor is the quietest level a meter shows.
const Floor = -60.0

// Meter listens to the default output only while someone is looking:
// Level starts a capture, which stops meterIdle after the last call.
type Meter struct {
	// Capture starts reading the default output as signed 16-bit stereo
	// at 48 kHz; tests replace it. nil: pw-record.
	Capture func(ctx context.Context) (io.ReadCloser, func() error, error)

	mu      sync.Mutex
	level   Level
	at      time.Time // when level was measured
	asked   time.Time
	keep    time.Time         // Recent keeps the capture running until then
	seconds map[int64]float64 // loudest peak (either channel) in each second
	running bool
	failed  time.Time // last failure; retried after meterRetry
}

var (
	meterIdle   = 10 * time.Second
	meterRetry  = 5 * time.Second
	meterWindow = 4800 // frames: 100 ms at 48 kHz
)

// Level returns the latest level, starting the capture if it isn't
// running.
func (m *Meter) Level() Level {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	m.asked = now
	if !m.running && now.Sub(m.failed) >= meterRetry {
		m.running = true
		go m.run()
	}
	l := m.level
	if now.Sub(m.at) > time.Second {
		l.Live, l.Left, l.Right = false, Floor, Floor
	}
	return l
}

// Recent returns the loudest peak (dBFS, either channel) in the last
// window, and false when nothing was measured then. It starts the capture
// and keeps it running for keep, so a caller asking every 30 seconds
// keeps the meter on.
func (m *Meter) Recent(window, keep time.Duration) (float64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if k := now.Add(keep); k.After(m.keep) {
		m.keep = k
	}
	if !m.running && now.Sub(m.failed) >= meterRetry {
		m.running = true
		go m.run()
	}
	from := now.Add(-window).Unix()
	peak, ok := Floor, false
	for s, p := range m.seconds {
		if s < now.Add(-time.Minute*5).Unix() {
			delete(m.seconds, s)
			continue
		}
		if s >= from {
			peak, ok = max(peak, p), true
		}
	}
	return peak, ok
}

func (m *Meter) idle() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return time.Since(m.asked) > meterIdle && time.Now().After(m.keep)
}

func (m *Meter) run() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := m.capture(ctx, cancel)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running = false
	if err != nil && ctx.Err() == nil {
		m.failed = time.Now()
		m.level = Level{Left: Floor, Right: Floor, Error: err.Error()}
		m.at = time.Now()
	}
}

func (m *Meter) capture(ctx context.Context, cancel func()) error {
	start := m.Capture
	if start == nil {
		start = pwRecord
	}
	r, wait0, err := start(ctx)
	if err != nil {
		return err
	}
	// The process is always waited for, once, so none is left behind.
	var once sync.Once
	var werr error
	wait := func() error { once.Do(func() { r.Close(); werr = wait0() }); return werr }
	defer wait()
	// Stop once nobody has asked for a while.
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if m.idle() {
					cancel()
					return
				}
			}
		}
	}()
	br := bufio.NewReaderSize(r, 64<<10)
	frame := make([]byte, 4)
	var peakL, peakR, n int
	for {
		if _, err := io.ReadFull(br, frame); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if werr := wait(); werr != nil {
				return werr
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return errors.New("sound capture stopped")
			}
			return err
		}
		l := abs16(int16(binary.LittleEndian.Uint16(frame[0:])))
		rr := abs16(int16(binary.LittleEndian.Uint16(frame[2:])))
		peakL, peakR = max(peakL, l), max(peakR, rr)
		if n++; n >= meterWindow {
			m.mu.Lock()
			m.level = Level{Left: dBFS(peakL), Right: dBFS(peakR), Live: true}
			m.at = time.Now()
			if m.seconds == nil {
				m.seconds = map[int64]float64{}
			}
			sec := m.at.Unix()
			if p, ok := m.seconds[sec]; !ok || max(m.level.Left, m.level.Right) > p {
				m.seconds[sec] = max(m.level.Left, m.level.Right)
			}
			m.mu.Unlock()
			peakL, peakR, n = 0, 0, 0
		}
	}
}

func abs16(v int16) int {
	if v < 0 {
		return -int(v)
	}
	return int(v)
}

// dBFS turns a 16-bit peak into decibels below full scale, rounded to a
// tenth, and no lower than Floor.
func dBFS(peak int) float64 {
	if peak <= 0 {
		return Floor
	}
	db := 20 * math.Log10(float64(peak)/32768)
	if db < Floor {
		return Floor
	}
	return math.Round(db*10) / 10
}

// pwRecord captures the default output's monitor: what the room hears.
func pwRecord(ctx context.Context) (io.ReadCloser, func() error, error) {
	cmd := exec.CommandContext(ctx, "pw-record", "--raw", "--format", "s16", "--rate", "48000", "--channels", "2",
		"-P", "{ stream.capture.sink = true node.name = roomnode-meter node.description = \"Sound meter\" }", "-")
	cmd.Env = os.Environ()
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		cmd.Env = append(cmd.Env, fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d", os.Getuid()))
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("pw-record: %w", err)
	}
	wait := func() error {
		err := cmd.Wait()
		if s := strings.TrimSpace(stderr.String()); s != "" && err != nil {
			return fmt.Errorf("pw-record: %s", s)
		}
		if err != nil {
			return fmt.Errorf("pw-record: %w", err)
		}
		return nil
	}
	return out, wait, nil
}
