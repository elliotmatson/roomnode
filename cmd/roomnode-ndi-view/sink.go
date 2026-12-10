package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"time"
)

// sink is one gst-launch pipeline fed through its stdin. It is (re)started
// with new arguments when the format changes, and after it exits (waiting
// a second between attempts so a broken pipeline doesn't spin).
type sink struct {
	gst, name string
	key       string
	// own: the pipeline makes its own picture (run), so closing it
	// stops it at once instead of waiting for it to drain its input.
	own      bool
	cmd      *exec.Cmd
	w        io.WriteCloser
	failedAt time.Time
}

func (s *sink) write(args []string, data []byte) {
	key := fmt.Sprint(args)
	if s.cmd != nil && s.key != key {
		s.close()
	}
	if s.cmd == nil {
		if time.Since(s.failedAt) < time.Second {
			return
		}
		if err := s.start(args); err != nil {
			log.Printf("%s: %v", s.name, err)
			s.failedAt = time.Now()
			return
		}
		s.key = key
	}
	if _, err := s.w.Write(data); err != nil {
		log.Printf("%s pipeline stopped: %v", s.name, err)
		s.close()
		s.failedAt = time.Now()
	}
}

// run starts a pipeline that makes its own picture (nothing is written to
// it), unless it is already running.
func (s *sink) run(args []string) error {
	if s.cmd != nil {
		return nil
	}
	if err := s.start(args); err != nil {
		return err
	}
	s.key, s.own = fmt.Sprint(args), true
	return nil
}

func (s *sink) start(args []string) error {
	cmd := exec.Command(s.gst, args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.SysProcAttr = sysProcAttr()
	w, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	s.cmd, s.w = cmd, w
	return nil
}

func (s *sink) close() {
	if s.cmd == nil {
		return
	}
	s.w.Close()
	done := make(chan struct{})
	go func() { s.cmd.Wait(); close(done) }()
	wait := 2 * time.Second
	if s.own {
		s.cmd.Process.Signal(os.Interrupt)
		wait = 500 * time.Millisecond
	}
	select {
	case <-done:
	case <-time.After(wait):
		s.cmd.Process.Kill()
		<-done
	}
	s.cmd, s.w, s.key, s.own = nil, nil, "", false
}
