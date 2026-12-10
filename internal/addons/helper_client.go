package addons

import (
	"github.com/elliotmatson/roomnode/internal/osupdate"
	"github.com/elliotmatson/roomnode/internal/sysconf"

	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"time"
)

// HelperClient sends add-on side effects to a Helper over its unix socket.
// It implements ServiceManager, Runner and FS.
type HelperClient struct {
	Socket string
}

// HelperEnv returns an Env whose side effects all go through the helper at
// socket, using the helper's own add-on and unit directories.
func HelperEnv(ctx context.Context, socket string) (Env, error) {
	c := HelperClient{Socket: socket}
	env := DefaultEnv()
	env.Services, env.Run, env.FS, env.Installer = c, c, c, c
	env.BaseDir = DefaultHelperBaseDir
	base, unit, err := c.Info(ctx)
	if err != nil {
		return env, err
	}
	env.BaseDir, env.UnitDir = base, unit
	return env, nil
}

const helperFSTimeout = 30 * time.Second

func (c HelperClient) call(ctx context.Context, req helperRequest) (helperResponse, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, helperOpTimeout)
		defer cancel()
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return helperResponse{}, fmt.Errorf("addon helper: %w", err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return helperResponse{}, fmt.Errorf("addon helper: %w", err)
	}
	var resp helperResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return helperResponse{}, fmt.Errorf("addon helper: no response (refused or failed): %w", err)
	}
	return resp, nil
}

func (r helperResponse) err(op, p string) error {
	if r.Err == "" {
		return nil
	}
	if r.NotExist {
		return &fs.PathError{Op: op, Path: p, Err: fs.ErrNotExist}
	}
	return errors.New(r.Err)
}

func (c HelperClient) simple(ctx context.Context, req helperRequest) error {
	r, err := c.call(ctx, req)
	if err != nil {
		return err
	}
	return r.err(req.Op, req.Path)
}

// Info returns the helper's add-on and unit directories.
func (c HelperClient) Info(ctx context.Context) (baseDir, unitDir string, err error) {
	r, err := c.call(ctx, helperRequest{Op: "info"})
	if err != nil {
		return "", "", err
	}
	return r.BaseDir, r.UnitDir, r.err("info", "")
}

func (c HelperClient) DaemonReload(ctx context.Context) error {
	return c.simple(ctx, helperRequest{Op: "daemon-reload"})
}
func (c HelperClient) Enable(ctx context.Context, u string) error {
	return c.simple(ctx, helperRequest{Op: "enable", Unit: u})
}
func (c HelperClient) Disable(ctx context.Context, u string) error {
	return c.simple(ctx, helperRequest{Op: "disable", Unit: u})
}
func (c HelperClient) Start(ctx context.Context, u string) error {
	return c.simple(ctx, helperRequest{Op: "start", Unit: u})
}
func (c HelperClient) Stop(ctx context.Context, u string) error {
	return c.simple(ctx, helperRequest{Op: "stop", Unit: u})
}
func (c HelperClient) Restart(ctx context.Context, u string) error {
	return c.simple(ctx, helperRequest{Op: "restart", Unit: u})
}

// State implements ServiceManager.
func (c HelperClient) State(ctx context.Context, u string) (UnitState, error) {
	r, err := c.call(ctx, helperRequest{Op: "state", Unit: u})
	if err != nil {
		return UnitState{}, err
	}
	return r.State, r.err("state", "")
}

// Run implements Runner.
func (c HelperClient) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	r, err := c.call(ctx, helperRequest{Op: "run", Name: name, Args: args})
	if err != nil {
		return nil, err
	}
	return r.Out, r.err("run", "")
}

func fsCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), helperFSTimeout)
}

// ReadFile implements FS.
func (c HelperClient) ReadFile(name string) ([]byte, error) {
	ctx, cancel := fsCtx()
	defer cancel()
	r, err := c.call(ctx, helperRequest{Op: "read", Path: name})
	if err != nil {
		return nil, err
	}
	if err := r.err("open", name); err != nil {
		return nil, err
	}
	return r.Out, nil
}

// WriteFile implements FS.
func (c HelperClient) WriteFile(name string, data []byte, perm fs.FileMode, group string) error {
	ctx, cancel := fsCtx()
	defer cancel()
	return c.simple(ctx, helperRequest{Op: "write", Path: name, Data: data, Mode: uint32(perm), Group: group})
}

// Install implements Installer: the helper looks up and downloads the build
// of name that w asks for, in the background.
func (c HelperClient) Install(ctx context.Context, name string, w Want) error {
	var data []byte
	if w != (Want{}) {
		data, _ = json.Marshal(w)
	}
	return c.simple(ctx, helperRequest{Op: "install", Name: name, Data: data})
}

// InstallStatus implements Installer.
func (c HelperClient) InstallStatus(ctx context.Context, name string) (InstallStatus, error) {
	r, err := c.call(ctx, helperRequest{Op: "install-status", Name: name})
	if err != nil {
		return InstallStatus{}, err
	}
	if err := r.err("install-status", ""); err != nil {
		return InstallStatus{}, err
	}
	if r.Install == nil {
		return InstallStatus{}, errors.New("addon helper: no install status")
	}
	return *r.Install, nil
}

// Remove implements FS.
func (c HelperClient) Remove(name string) error {
	ctx, cancel := fsCtx()
	defer cancel()
	return c.simple(ctx, helperRequest{Op: "remove", Path: name})
}

// ApplyIdentity implements sysconf.Applier.
func (c HelperClient) ApplyIdentity(ctx context.Context) error {
	return c.simple(ctx, helperRequest{Op: "apply-identity"})
}

// SetPort implements sysconf.Applier.
func (c HelperClient) SetPort(ctx context.Context, cfg sysconf.PortConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return c.simple(ctx, helperRequest{Op: "set-port", Data: b})
}

// ScanWiFi implements sysconf.Applier.
func (c HelperClient) ScanWiFi(ctx context.Context, device string) ([]sysconf.WiFiNetwork, error) {
	r, err := c.call(ctx, helperRequest{Op: "wifi-scan", Name: device})
	if err != nil {
		return nil, err
	}
	if err := r.err("wifi-scan", ""); err != nil {
		return nil, err
	}
	var nets []sysconf.WiFiNetwork
	err = json.Unmarshal(r.Out, &nets)
	return nets, err
}

// SetWiFiCountry implements sysconf.Applier.
func (c HelperClient) SetWiFiCountry(ctx context.Context, code string) error {
	return c.simple(ctx, helperRequest{Op: "wifi-country", Name: code})
}

// StartUpdate starts an OS update (osupdate.Installer).
func (c HelperClient) StartUpdate(ctx context.Context, r osupdate.Request) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return c.simple(ctx, helperRequest{Op: "os-update", Data: b})
}

// BootLog returns the system log of the current start, or of the one
// before it when previous is set.
func (c HelperClient) BootLog(ctx context.Context, previous bool) ([]byte, error) {
	name := "current"
	if previous {
		name = "previous"
	}
	r, err := c.call(ctx, helperRequest{Op: "boot-log", Name: name})
	if err != nil {
		return nil, err
	}
	if err := r.err("boot-log", ""); err != nil {
		return nil, err
	}
	return r.Out, nil
}

// UpdateStatus reports the OS update in progress.
func (c HelperClient) UpdateStatus(ctx context.Context) (osupdate.Status, error) {
	r, err := c.call(ctx, helperRequest{Op: "os-update-status"})
	if err != nil {
		return osupdate.Status{}, err
	}
	if err := r.err("os-update-status", ""); err != nil {
		return osupdate.Status{}, err
	}
	var st osupdate.Status
	err = json.Unmarshal(r.Out, &st)
	return st, err
}

// Reboot restarts the device.
func (c HelperClient) Reboot(ctx context.Context) error {
	return c.simple(ctx, helperRequest{Op: "reboot"})
}
