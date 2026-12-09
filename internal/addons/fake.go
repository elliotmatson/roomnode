package addons

import (
	"context"
	"io/fs"
	"os"
	"sort"
	"strings"
	"sync"
)

// FakeServices is an in-memory ServiceManager for tests. It records every
// call as "verb unit" and tracks a simple active/enabled state per unit.
type FakeServices struct {
	mu     sync.Mutex
	Calls  []string
	States map[string]UnitState
	Fail   map[string]error // keyed by "verb unit"
}

// NewFakeServices returns an empty FakeServices.
func NewFakeServices() *FakeServices {
	return &FakeServices{States: map[string]UnitState{}, Fail: map[string]error{}}
}

func (f *FakeServices) do(verb, unit string, mut func(*UnitState)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.TrimSpace(verb + " " + unit)
	f.Calls = append(f.Calls, key)
	if err := f.Fail[key]; err != nil {
		return err
	}
	if mut != nil {
		st := f.States[unit]
		st.LoadState = "loaded"
		mut(&st)
		f.States[unit] = st
	}
	return nil
}

func (f *FakeServices) DaemonReload(context.Context) error { return f.do("daemon-reload", "", nil) }
func (f *FakeServices) Enable(_ context.Context, u string) error {
	return f.do("enable", u, func(s *UnitState) { s.UnitFileState, s.ActiveState = "enabled", "active" })
}
func (f *FakeServices) Disable(_ context.Context, u string) error {
	return f.do("disable", u, func(s *UnitState) { s.UnitFileState, s.ActiveState = "disabled", "inactive" })
}
func (f *FakeServices) Start(_ context.Context, u string) error {
	return f.do("start", u, func(s *UnitState) { s.ActiveState = "active" })
}
func (f *FakeServices) Stop(_ context.Context, u string) error {
	return f.do("stop", u, func(s *UnitState) { s.ActiveState = "inactive" })
}
func (f *FakeServices) Restart(_ context.Context, u string) error {
	return f.do("restart", u, func(s *UnitState) { s.ActiveState = "active" })
}

// State implements ServiceManager.
func (f *FakeServices) State(_ context.Context, u string) (UnitState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.States[u]
	if !ok {
		return UnitState{LoadState: "not-found", ActiveState: "inactive"}, nil
	}
	return st, nil
}

// Reset clears recorded calls.
func (f *FakeServices) Reset() {
	f.mu.Lock()
	f.Calls = nil
	f.mu.Unlock()
}

// FakeRunner records commands and returns canned output keyed by the full
// command line or by its first word.
type FakeRunner struct {
	mu    sync.Mutex
	Calls []string
	Out   map[string]string
	Err   map[string]error
}

// NewFakeRunner returns an empty FakeRunner.
func NewFakeRunner() *FakeRunner {
	return &FakeRunner{Out: map[string]string{}, Err: map[string]error{}}
}

// Run implements Runner.
func (f *FakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := strings.Join(append([]string{name}, args...), " ")
	f.Calls = append(f.Calls, line)
	for _, k := range []string{line, name} {
		if err, ok := f.Err[k]; ok {
			return []byte(f.Out[k]), err
		}
		if out, ok := f.Out[k]; ok {
			return []byte(out), nil
		}
	}
	return nil, nil
}

// MemFS is an in-memory FS for tests.
type MemFS struct {
	mu    sync.Mutex
	Files map[string][]byte
	Modes map[string]fs.FileMode
	Group map[string]string
}

// NewMemFS returns an empty MemFS.
func NewMemFS() *MemFS {
	return &MemFS{Files: map[string][]byte{}, Modes: map[string]fs.FileMode{}, Group: map[string]string{}}
}

func (m *MemFS) ReadFile(name string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.Files[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: os.ErrNotExist}
	}
	return append([]byte(nil), b...), nil
}

func (m *MemFS) WriteFile(name string, data []byte, perm fs.FileMode, group string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Files[name] = append([]byte(nil), data...)
	m.Modes[name] = perm
	m.Group[name] = group
	return nil
}

func (m *MemFS) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.Files, name)
	return nil
}

// FakeInstaller is an Installer for tests: it records Install calls and
// reports States (default: installed at the pinned version).
type FakeInstaller struct {
	mu     sync.Mutex
	Calls  []string
	Wants  []Want
	States map[string]InstallStatus
	Err    error
}

// NewFakeInstaller returns an empty FakeInstaller.
func NewFakeInstaller() *FakeInstaller { return &FakeInstaller{States: map[string]InstallStatus{}} }

// Install implements Installer.
func (f *FakeInstaller) Install(_ context.Context, name string, w Want) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, name)
	f.Wants = append(f.Wants, w)
	return f.Err
}

// InstallStatus implements Installer.
func (f *FakeInstaller) InstallStatus(_ context.Context, name string) (InstallStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.States[name]; ok {
		return st, nil
	}
	v := ""
	if r := Releases[name]; r != nil {
		v = r.Version
	}
	return InstallStatus{State: InstallDone, Version: v, Installed: v}, nil
}

// Names returns the stored paths, sorted.
func (m *MemFS) Names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.Files {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
