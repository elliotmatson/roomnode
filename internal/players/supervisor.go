package players

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Cmd is a program to run.
type Cmd struct {
	Path string
	Args []string
	Env  []string // appended to the parent environment
	// Before, if set, runs before each start (and restart).
	Before func() `json:"-"`
	// Files, if set, gives the child's extra file descriptors (3, 4, …)
	// for each start; ExecStart closes them in the parent once started.
	Files func() ([]*os.File, error) `json:"-"`
}

func (c Cmd) String() string { return fmt.Sprint(append([]string{c.Path}, c.Args...)) }

// Proc is a running process.
type Proc interface {
	PID() int
	Wait() error // returns when the process exits
	Stop() error // ask it to exit (SIGTERM, then SIGKILL); Wait still returns
}

// StartFunc launches a process whose combined stdout/stderr goes to out.
type StartFunc func(cmd Cmd, out io.Writer) (Proc, error)

// ExecStart launches real processes in their own process group so Stop
// also reaches children (Chromium spawns many).
func ExecStart(cmd Cmd, out io.Writer) (Proc, error) {
	c := exec.Command(cmd.Path, cmd.Args...)
	c.Env = append(os.Environ(), cmd.Env...)
	c.Stdout, c.Stderr = out, out
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A child left holding the output pipe (Chromium helpers) must not
	// keep Wait from returning after the process itself exits.
	c.WaitDelay = 5 * time.Second
	if cmd.Files != nil {
		fs, err := cmd.Files()
		if err != nil {
			return nil, err
		}
		c.ExtraFiles = fs
		defer func() {
			for _, f := range fs {
				f.Close()
			}
		}()
	}
	if err := c.Start(); err != nil {
		return nil, err
	}
	p := &execProc{c: c, done: make(chan struct{})}
	go func() { p.err = c.Wait(); close(p.done) }()
	return p, nil
}

type execProc struct {
	c    *exec.Cmd
	done chan struct{}
	err  error
}

func (p *execProc) PID() int    { return p.c.Process.Pid }
func (p *execProc) Wait() error { <-p.done; return p.err }
func (p *execProc) Stop() error {
	pgid := -p.c.Process.Pid
	_ = syscall.Kill(pgid, syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(pgid, syscall.SIGKILL)
	}
	return nil
}

// Supervisor keeps one command running, restarting it with exponential
// backoff when it exits. A run longer than StableAfter resets the backoff.
type Supervisor struct {
	Name        string
	Start       StartFunc    // default ExecStart
	OnLine      func(string) // each output line
	OnChange    func()       // running state changed
	MinBackoff  time.Duration
	MaxBackoff  time.Duration
	StableAfter time.Duration
	Log         *slog.Logger

	mu       sync.Mutex
	cancel   context.CancelFunc
	done     chan struct{}
	running  bool
	pid      int
	restarts int
	lastErr  error
}

// State is a snapshot of the supervised process.
type State struct {
	Running  bool
	PID      int
	Restarts int
	Err      error
}

// State returns the current state.
func (s *Supervisor) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return State{s.running, s.pid, s.restarts, s.lastErr}
}

// Active reports whether the supervisor loop is running (even if the
// process is between restarts).
func (s *Supervisor) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cancel != nil
}

// Run starts supervising cmd, replacing any previous command.
func (s *Supervisor) Run(ctx context.Context, cmd Cmd) {
	s.Stop()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.mu.Lock()
	s.cancel, s.done, s.restarts, s.lastErr = cancel, done, 0, nil
	s.mu.Unlock()
	go s.loop(ctx, cmd, done)
}

// Stop stops the process and waits for it to exit.
func (s *Supervisor) Stop() {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.cancel, s.done = nil, nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

func (s *Supervisor) defaults() {
	if s.Start == nil {
		s.Start = ExecStart
	}
	if s.MinBackoff == 0 {
		s.MinBackoff = time.Second
	}
	if s.MaxBackoff == 0 {
		s.MaxBackoff = 30 * time.Second
	}
	if s.StableAfter == 0 {
		s.StableAfter = time.Minute
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
}

func (s *Supervisor) setRunning(r bool, pid int, err error) {
	s.mu.Lock()
	s.running, s.pid = r, pid
	if err != nil {
		s.lastErr = err
	}
	s.mu.Unlock()
	if s.OnChange != nil {
		s.OnChange()
	}
}

func (s *Supervisor) loop(ctx context.Context, cmd Cmd, done chan struct{}) {
	defer close(done)
	s.defaults()
	backoff := s.MinBackoff
	for {
		began := time.Now()
		lw := &lineWriter{fn: s.OnLine}
		if cmd.Before != nil {
			cmd.Before()
		}
		p, err := s.Start(cmd, lw)
		if err != nil {
			s.Log.Error("player start failed", "player", s.Name, "cmd", cmd.String(), "err", err)
			s.setRunning(false, 0, fmt.Errorf("start %s: %w", cmd.Path, err))
		} else {
			s.Log.Info("player started", "player", s.Name, "pid", p.PID())
			s.setRunning(true, p.PID(), nil)
			exited := make(chan error, 1)
			go func() { exited <- p.Wait() }()
			select {
			case err = <-exited:
				lw.flush()
				if err == nil {
					err = errors.New("exited")
				}
				s.Log.Warn("player exited", "player", s.Name, "err", err)
				s.setRunning(false, 0, fmt.Errorf("%s: %w", cmd.Path, err))
			case <-ctx.Done():
				p.Stop()
				<-exited
				lw.flush()
				s.setRunning(false, 0, nil)
				return
			}
		}
		if time.Since(began) >= s.StableAfter {
			backoff = s.MinBackoff
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
		s.mu.Lock()
		s.restarts++
		s.mu.Unlock()
		backoff = min(backoff*2, s.MaxBackoff)
	}
}

// lineWriter splits output into lines. exec.Cmd serialises writes when
// Stdout and Stderr are the same writer.
type lineWriter struct {
	fn  func(string)
	buf []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := string(bytes.TrimRight(w.buf[:i], "\r"))
		w.buf = w.buf[i+1:]
		if w.fn != nil {
			w.fn(line)
		}
	}
	if len(w.buf) > 64<<10 { // runaway line without newline
		w.flush()
	}
	return len(p), nil
}

func (w *lineWriter) flush() {
	if len(w.buf) > 0 && w.fn != nil {
		w.fn(string(w.buf))
	}
	w.buf = nil
}
