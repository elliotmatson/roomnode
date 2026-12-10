// Package addons manages optional per-device services (Companion, Companion
// Satellite, USB/IP, ser2net, NUT, Tailscale, Beszel agent).
//
// Each add-on is a config.Section. On Set it validates, renders its config
// files into a writable directory (default /var/lib/roomnode/addons/<name>/),
// writes any systemd unit or drop-in into a runtime unit directory (default
// /run/systemd/system, which is writable even on a read-only root) and then
// enables/starts/restarts or stops its systemd unit through a ServiceManager.
//
// All side effects (systemctl, other commands, files) go through the
// ServiceManager, Runner and FS interfaces so tests run on any OS.
package addons

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

// Runner runs an external command and returns its combined output.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner runs real commands.
type ExecRunner struct{}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// UnitState is the subset of `systemctl show` the dashboard cares about.
type UnitState struct {
	LoadState     string `json:"load_state"`      // loaded, not-found, ...
	ActiveState   string `json:"active_state"`    // active, inactive, failed, ...
	SubState      string `json:"sub_state"`       // running, dead, ...
	UnitFileState string `json:"unit_file_state"` // enabled, disabled, static, ...
}

// Active reports whether the unit is running (or starting).
func (s UnitState) Active() bool {
	return s.ActiveState == "active" || s.ActiveState == "activating" || s.ActiveState == "reloading"
}

// ServiceManager controls systemd units.
type ServiceManager interface {
	DaemonReload(ctx context.Context) error
	Enable(ctx context.Context, unit string) error  // enable --now
	Disable(ctx context.Context, unit string) error // disable --now
	Start(ctx context.Context, unit string) error
	Stop(ctx context.Context, unit string) error
	Restart(ctx context.Context, unit string) error
	State(ctx context.Context, unit string) (UnitState, error)
}

// Systemctl is the real ServiceManager; it shells out to systemctl.
type Systemctl struct{ Run Runner }

func (s Systemctl) run(ctx context.Context, args ...string) ([]byte, error) {
	r := s.Run
	if r == nil {
		r = ExecRunner{}
	}
	return r.Run(ctx, "systemctl", args...)
}

func (s Systemctl) DaemonReload(ctx context.Context) error {
	_, err := s.run(ctx, "daemon-reload")
	return err
}
func (s Systemctl) Enable(ctx context.Context, u string) error {
	_, err := s.run(ctx, "enable", "--now", "--", u)
	return err
}
func (s Systemctl) Disable(ctx context.Context, u string) error {
	_, err := s.run(ctx, "disable", "--now", "--", u)
	return err
}
func (s Systemctl) Start(ctx context.Context, u string) error {
	_, err := s.run(ctx, "start", "--", u)
	return err
}
func (s Systemctl) Stop(ctx context.Context, u string) error {
	_, err := s.run(ctx, "stop", "--", u)
	return err
}
func (s Systemctl) Restart(ctx context.Context, u string) error {
	_, err := s.run(ctx, "restart", "--", u)
	return err
}

// State implements ServiceManager.
func (s Systemctl) State(ctx context.Context, u string) (UnitState, error) {
	out, err := s.run(ctx, "show", "--property=LoadState,ActiveState,SubState,UnitFileState", "--", u)
	if err != nil {
		return UnitState{}, err
	}
	return ParseShow(out), nil
}

// ParseShow parses `systemctl show` key=value output.
func ParseShow(out []byte) UnitState {
	var st UnitState
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		switch k {
		case "LoadState":
			st.LoadState = v
		case "ActiveState":
			st.ActiveState = v
		case "SubState":
			st.SubState = v
		case "UnitFileState":
			st.UnitFileState = v
		}
	}
	return st
}

// FS is the file-system surface add-ons use.
type FS interface {
	ReadFile(name string) ([]byte, error)
	// WriteFile atomically replaces name, creating parent directories.
	// group, if non-empty, is the owning group (e.g. "nut").
	WriteFile(name string, data []byte, perm fs.FileMode, group string) error
	Remove(name string) error // missing files are not an error
}

// OSFS is the real FS.
type OSFS struct{}

func (OSFS) ReadFile(name string) ([]byte, error) { return os.ReadFile(name) }

func (OSFS) Remove(name string) error {
	if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (OSFS) WriteFile(name string, data []byte, perm fs.FileMode, group string) error {
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(name)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		return err
	}
	if group != "" {
		g, err := user.LookupGroup(group)
		if err != nil {
			return err
		}
		gid, _ := strconv.Atoi(g.Gid)
		if err := os.Chown(tmp, -1, gid); err != nil {
			return err
		}
	}
	return os.Rename(tmp, name)
}

// Env bundles paths and side-effect interfaces shared by all add-ons.
type Env struct {
	// BaseDir holds one writable directory per add-on.
	BaseDir string
	// UnitDir receives generated units and drop-ins. /run/systemd/system is
	// writable on a read-only root and is re-populated by Set at every boot.
	UnitDir  string
	Services ServiceManager
	Run      Runner
	FS       FS
	Log      *slog.Logger
	// UnitEnv returns a unit's Environment= variables (systemctl show; no
	// root needed). Used to read in an existing Beszel agent's settings.
	UnitEnv func(ctx context.Context, unit string) (map[string]string, error)
	// Installer installs downloaded add-ons (Companion, Satellite). Default:
	// a LocalInstaller on BaseDir, UnitDir and Services.
	Installer Installer
	// DashboardPort is the local port of roomnoded's dashboard, for
	// sharing it over Tailscale. 0: 80.
	DashboardPort int
	// companionPort returns Companion's web port (set by All).
	companionPort func() int
}

// DefaultEnv returns the production environment.
func DefaultEnv() Env {
	return Env{
		BaseDir:  "/var/lib/roomnode/addons",
		UnitDir:  "/run/systemd/system",
		Services: Systemctl{Run: ExecRunner{}},
		Run:      ExecRunner{},
		FS:       OSFS{},
		Log:      slog.Default(),
		UnitEnv:  systemdUnitEnv,
	}
}

func systemdUnitEnv(ctx context.Context, unit string) (map[string]string, error) {
	out, err := exec.CommandContext(ctx, "systemctl", "show", "-p", "Environment", "--value", unit).Output()
	if err != nil {
		return nil, err
	}
	return ParseUnitEnv(string(out)), nil
}

// ParseUnitEnv parses `systemctl show -p Environment --value` output:
// space-separated KEY=value words, a word may be double-quoted.
func ParseUnitEnv(s string) map[string]string {
	out := map[string]string{}
	var words []string
	var cur strings.Builder
	inQ, have := false, false
	for _, r := range strings.TrimSpace(s) {
		switch {
		case r == '"':
			inQ, have = !inQ, true
		case (r == ' ' || r == '\n' || r == '\t') && !inQ:
			if have {
				words = append(words, cur.String())
				cur.Reset()
				have = false
			}
		default:
			cur.WriteRune(r)
			have = true
		}
	}
	if have {
		words = append(words, cur.String())
	}
	for _, w := range words {
		if k, v, ok := strings.Cut(w, "="); ok && k != "" {
			out[k] = v
		}
	}
	return out
}

func (e Env) withDefaults() Env {
	d := DefaultEnv()
	if e.DashboardPort == 0 {
		e.DashboardPort = 80
	}
	if e.BaseDir == "" {
		e.BaseDir = d.BaseDir
	}
	if e.UnitDir == "" {
		e.UnitDir = d.UnitDir
	}
	if e.Services == nil {
		e.Services = d.Services
	}
	if e.Run == nil {
		e.Run = d.Run
	}
	if e.FS == nil {
		e.FS = d.FS
	}
	if e.Log == nil {
		e.Log = d.Log
	}
	if e.UnitEnv == nil {
		e.UnitEnv = d.UnitEnv
	}
	if e.Installer == nil {
		e.Installer = &LocalInstaller{BaseDir: e.BaseDir, UnitDir: e.UnitDir, Services: e.Services, Log: e.Log}
	}
	return e
}
