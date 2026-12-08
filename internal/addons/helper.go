package addons

// The privileged helper. roomnoded runs as the unprivileged roomnode user
// (it shares the sway session), but applying add-ons writes units into
// /run/systemd/system, writes config files and runs systemctl, usbip and
// tailscale, all of which need root. cmd/roomnode-helper runs a Helper as
// root on a unix socket; roomnoded's Env uses a HelperClient for its
// ServiceManager, Runner and FS.
//
// The helper is not a generic root shell. Every request is checked against a
// fixed allowlist:
//   - systemctl only for the add-on units (managedUnits) plus daemon-reload;
//   - commands only for the exact usbip/tailscale/version invocations the
//     add-ons make, with each argument validated;
//   - files only at the exact paths add-ons use under the helper's own add-on
//     directory and the unit directory (plus the default Companion Satellite
//     config), with the exact mode and group each uses, no symlinks on the
//     way, and units and drop-ins whose content is what the add-on renders.
//   - peers other than root and the configured uid are refused (SO_PEERCRED).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultHelperSocket is where cmd/roomnode-helper listens.
const DefaultHelperSocket = "/run/roomnode-helper/helper.sock"

// DefaultHelperBaseDir is the helper's add-on directory. It must not be
// inside a directory the roomnode user can write (so not under
// /var/lib/roomnode), or roomnode could swap in a symlink.
const DefaultHelperBaseDir = "/var/lib/roomnode-addons"

const (
	maxHelperRequest = 1 << 20
	helperOpTimeout  = 4 * time.Minute
)

type helperRequest struct {
	Op    string   `json:"op"`
	Unit  string   `json:"unit,omitempty"`
	Name  string   `json:"name,omitempty"`
	Args  []string `json:"args,omitempty"`
	Path  string   `json:"path,omitempty"`
	Data  []byte   `json:"data,omitempty"`
	Mode  uint32   `json:"mode,omitempty"`
	Group string   `json:"group,omitempty"`
}

type helperResponse struct {
	Out      []byte    `json:"out,omitempty"`
	Err      string    `json:"err,omitempty"`
	NotExist bool      `json:"not_exist,omitempty"`
	State    UnitState `json:"state"`
	BaseDir  string    `json:"base_dir,omitempty"`
	UnitDir  string    `json:"unit_dir,omitempty"`
}

// managedUnits are the units the helper will run systemctl on.
var managedUnits = map[string]bool{
	CompanionUnit: true, SatelliteUnit: true, USBIPUnit: true, Ser2netUnit: true,
	NUTUnit: true, TailscaleUnit: true, BeszelUnit: true,
}

// generatedUnits are the unit files the helper will write into UnitDir.
var generatedUnits = map[string]bool{CompanionUnit: true, USBIPUnit: true}

// fileRule is the mode and group an add-on file must be written with.
type fileRule struct {
	mode  fs.FileMode
	group string
}

// baseFiles are the only files under BaseDir the helper reads or writes.
var baseFiles = map[string]fileRule{
	"nut/nut.conf":            {0o644, ""},
	"nut/ups.conf":            {0o644, ""},
	"nut/upsd.conf":           {0o640, "nut"},
	"nut/upsd.users":          {0o640, "nut"},
	"ser2net/ser2net.yaml":    {0o644, ""},
	"tailscale/authkey":       {0o600, ""},
	"beszel/beszel-agent.env": {0o600, ""},
}

// Helper serves add-on side effects as root over a unix socket.
type Helper struct {
	BaseDir string // add-on directory (root-owned)
	UnitDir string // generated units and drop-ins
	// ExtraFiles are absolute paths outside BaseDir that may be read and
	// written with mode 0644 (the Companion Satellite config).
	ExtraFiles []string
	// AllowUID is the uid served besides root (the roomnode user).
	AllowUID int

	Services ServiceManager
	Run      Runner
	FS       FS
	Log      *slog.Logger

	// PeerUID returns the uid of the process on the other end of conn.
	// Defaults to SO_PEERCRED (Linux) or LOCAL_PEERCRED (macOS).
	PeerUID func(net.Conn) (int, error)
	// TrustedBinary vets the Companion "binary" runtime launcher, which
	// systemd runs as root. Defaults to: owned by root and not group- or
	// world-writable, nor any directory above it.
	TrustedBinary func(string) error

	resolved map[string]string // root dir -> symlink-resolved path
}

func (h *Helper) prepare() error {
	if h.Services == nil {
		h.Services = Systemctl{Run: ExecRunner{}}
	}
	if h.Run == nil {
		h.Run = ExecRunner{}
	}
	if h.FS == nil {
		h.FS = OSFS{}
	}
	if h.Log == nil {
		h.Log = slog.Default()
	}
	if h.PeerUID == nil {
		h.PeerUID = peerUID
	}
	if h.TrustedBinary == nil {
		h.TrustedBinary = rootOwnedPath
	}
	h.resolved = map[string]string{}
	roots := []string{h.BaseDir, h.UnitDir}
	for _, f := range h.ExtraFiles {
		roots = append(roots, filepath.Dir(f))
	}
	for _, r := range roots {
		if !filepath.IsAbs(r) || filepath.Clean(r) != r {
			return fmt.Errorf("helper: %q must be a clean absolute path", r)
		}
		res, err := filepath.EvalSymlinks(r)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && r != h.BaseDir && r != h.UnitDir {
				continue // e.g. no satellite user on this device
			}
			return fmt.Errorf("helper: %w", err)
		}
		h.resolved[r] = res
	}
	return nil
}

// Serve accepts connections on ln until ctx is done.
func (h *Helper) Serve(ctx context.Context, ln net.Listener) error {
	if err := h.prepare(); err != nil {
		return err
	}
	go func() { <-ctx.Done(); ln.Close() }()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		go h.serveConn(ctx, c)
	}
}

func (h *Helper) serveConn(ctx context.Context, c net.Conn) {
	defer c.Close()
	uid, err := h.PeerUID(c)
	if err != nil || (uid != 0 && uid != h.AllowUID) {
		h.Log.Warn("addon helper: refused peer", "uid", uid, "err", err)
		return
	}
	var req helperRequest
	if err := json.NewDecoder(io.LimitReader(c, maxHelperRequest)).Decode(&req); err != nil {
		_ = json.NewEncoder(c).Encode(helperResponse{Err: "bad request: " + err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(ctx, helperOpTimeout)
	defer cancel()
	resp := h.handle(ctx, req)
	if resp.Err != "" && !(req.Op == "read" && resp.NotExist) {
		// A read of a file that doesn't exist yet is normal (add-ons check
		// for their previous output), so only real failures and refusals warn.
		h.Log.Warn("addon helper", "op", req.Op, "unit", req.Unit, "name", req.Name, "path", req.Path, "err", resp.Err)
	}
	_ = json.NewEncoder(c).Encode(resp)
}

func errResp(err error) helperResponse {
	if err == nil {
		return helperResponse{}
	}
	return helperResponse{Err: err.Error(), NotExist: errors.Is(err, fs.ErrNotExist)}
}

func (h *Helper) handle(ctx context.Context, req helperRequest) helperResponse {
	switch req.Op {
	case "info":
		return helperResponse{BaseDir: h.BaseDir, UnitDir: h.UnitDir}
	case "daemon-reload":
		return errResp(h.Services.DaemonReload(ctx))
	case "enable", "disable", "start", "stop", "restart", "state":
		if !managedUnits[req.Unit] {
			return errResp(fmt.Errorf("unit %q is not an add-on unit", req.Unit))
		}
		var err error
		switch req.Op {
		case "enable":
			err = h.Services.Enable(ctx, req.Unit)
		case "disable":
			err = h.Services.Disable(ctx, req.Unit)
		case "start":
			err = h.Services.Start(ctx, req.Unit)
		case "stop":
			err = h.Services.Stop(ctx, req.Unit)
		case "restart":
			err = h.Services.Restart(ctx, req.Unit)
		case "state":
			st, err := h.Services.State(ctx, req.Unit)
			r := errResp(err)
			r.State = st
			return r
		}
		return errResp(err)
	case "run":
		if err := h.checkRun(req.Name, req.Args); err != nil {
			return errResp(err)
		}
		out, err := h.Run.Run(ctx, req.Name, req.Args...)
		r := errResp(err)
		r.Out = out
		return r
	case "read":
		if _, err := h.checkPath(req.Path); err != nil {
			return errResp(err)
		}
		b, err := h.FS.ReadFile(req.Path)
		r := errResp(err)
		r.Out = b
		return r
	case "write":
		if err := h.checkWrite(req.Path, req.Data, fs.FileMode(req.Mode), req.Group); err != nil {
			return errResp(err)
		}
		return errResp(h.FS.WriteFile(req.Path, req.Data, fs.FileMode(req.Mode), req.Group))
	case "remove":
		if _, err := h.checkPath(req.Path); err != nil {
			return errResp(err)
		}
		return errResp(h.FS.Remove(req.Path))
	}
	return errResp(fmt.Errorf("unknown op %q", req.Op))
}

// ---- command allowlist ----

var (
	usbipListArgs = [][]string{{"list", "-l"}, {"list", "-p", "-l"}, {"list", "--parsable", "--local"}}
	versionProbes = map[string][]string{
		"usbip": {"version"}, "tailscale": {"version"}, "upsd": {"-V"}, "ser2net": {"-v"},
	}
)

func argsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// checkRun allows only the commands add-ons run.
func (h *Helper) checkRun(name string, args []string) error {
	deny := fmt.Errorf("command not allowed: %s %s", name, strings.Join(args, " "))
	if v, ok := versionProbes[name]; ok && argsEqual(args, v) {
		return nil
	}
	switch name {
	case "usbip":
		if len(args) == 3 && (args[0] == "bind" || args[0] == "unbind") && args[1] == "-b" && busIDRe.MatchString(args[2]) {
			return nil
		}
		for _, l := range usbipListArgs {
			if argsEqual(args, l) {
				return nil
			}
		}
	case "tailscale":
		switch {
		case argsEqual(args, []string{"down"}),
			argsEqual(args, []string{"status", "--json", "--peers=false"}):
			return nil
		case len(args) > 0 && args[0] == "up":
			if err := h.checkTailscaleUp(args[1:]); err != nil {
				return fmt.Errorf("%w: %v", deny, err)
			}
			return nil
		}
	}
	return deny
}

func (h *Helper) checkTailscaleUp(args []string) error {
	keyFile := path.Join(h.BaseDir, "tailscale", "authkey")
	seen := map[string]bool{}
	for _, a := range args {
		k, v, hasV := strings.Cut(a, "=")
		if seen[k] {
			return fmt.Errorf("duplicate %s", k)
		}
		seen[k] = true
		ok := false
		switch k {
		case "--reset":
			ok = !hasV
		case "--timeout":
			ok = v == "60s" || v == "5s"
		case "--accept-routes":
			ok = v == "true" || v == "false"
		case "--hostname":
			ok = labelRe.MatchString(v)
		case "--advertise-tags":
			ok = v != ""
			for _, t := range strings.Split(v, ",") {
				ok = ok && tagRe.MatchString(t)
			}
		case "--login-server":
			ok = urlRe.MatchString(v)
		case "--auth-key":
			ok = v == "file:"+keyFile
		}
		if !ok {
			return fmt.Errorf("argument %q", a)
		}
	}
	return nil
}

// ---- file allowlist ----

// cleanAbs rejects anything but a clean absolute path with no "..".
func cleanAbs(p string) error {
	if p == "" || !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.Contains(p, "..") || strings.ContainsRune(p, 0) {
		return fmt.Errorf("path %q must be clean and absolute", p)
	}
	return nil
}

// pathRule classifies p. kind is "base", "unit", "dropin" or "extra"; key is
// the base-relative path, unit name or extra path.
func (h *Helper) pathRule(p string) (kind, key, root string, err error) {
	if err := cleanAbs(p); err != nil {
		return "", "", "", err
	}
	if rel, ok := strings.CutPrefix(p, h.BaseDir+"/"); ok {
		if _, ok := baseFiles[rel]; ok {
			return "base", rel, h.BaseDir, nil
		}
	}
	if rel, ok := strings.CutPrefix(p, h.UnitDir+"/"); ok {
		if generatedUnits[rel] {
			return "unit", rel, h.UnitDir, nil
		}
		if u, ok := strings.CutSuffix(rel, ".d/roomnode.conf"); ok && (managedUnits[u] || isNUTDropInUnit(u)) {
			return "dropin", u, h.UnitDir, nil
		}
	}
	for _, f := range h.ExtraFiles {
		if p == f {
			return "extra", f, filepath.Dir(f), nil
		}
	}
	return "", "", "", fmt.Errorf("path %q is not an add-on file", p)
}

func isNUTDropInUnit(u string) bool {
	for _, n := range nutDropInUnits {
		if n == u {
			return true
		}
	}
	return false
}

// checkPath validates p for read/remove and returns its kind. It also checks
// that no directory between the allowed root and p is a symlink and that p
// itself, if present, is a regular file.
func (h *Helper) checkPath(p string) (string, error) {
	kind, _, root, err := h.pathRule(p)
	if err != nil {
		return "", err
	}
	if err := h.checkLinks(root, p); err != nil {
		return "", err
	}
	return kind, nil
}

func (h *Helper) checkLinks(root, p string) error {
	want, ok := h.resolved[root]
	if !ok {
		return fmt.Errorf("%s does not exist", root)
	}
	// The deepest existing ancestor of p must resolve to the same place
	// under the resolved root; anything below it doesn't exist yet.
	dir := filepath.Dir(p)
	for {
		if _, err := os.Lstat(dir); err == nil {
			break
		}
		if dir == root || len(dir) <= len(root) {
			return fmt.Errorf("%s does not exist", root)
		}
		dir = filepath.Dir(dir)
	}
	got, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return err
	}
	if got != filepath.Join(want, rel) {
		return fmt.Errorf("path %q goes through a symlink", p)
	}
	if fi, err := os.Lstat(p); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("path %q is not a regular file", p)
	}
	return nil
}

var beszelEnvLineRe = regexp.MustCompile(`^(#[^\n]*|KEY="[^"\\$` + "`" + `]*"|LISTEN=[0-9]{1,5}|HUB_URL="[^"\\$` + "`" + `]*"|TOKEN="[^"\\$` + "`" + `]*")$`)

func (h *Helper) checkWrite(p string, data []byte, mode fs.FileMode, group string) error {
	kind, key, root, err := h.pathRule(p)
	if err != nil {
		return err
	}
	rule := fileRule{0o644, ""}
	if kind == "base" {
		rule = baseFiles[key]
	}
	if mode != rule.mode || group != rule.group {
		return fmt.Errorf("%s must be written with mode %#o group %q", p, rule.mode, rule.group)
	}
	switch kind {
	case "unit":
		if err := h.checkUnitBody(key, string(data)); err != nil {
			return err
		}
	case "dropin":
		if err := h.checkDropIn(key, string(data)); err != nil {
			return err
		}
	case "base":
		if err := checkGeneratedConfig(key, data); err != nil {
			return err
		}
		if key == "beszel/beszel-agent.env" {
			for _, l := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
				if !beszelEnvLineRe.MatchString(l) {
					return fmt.Errorf("beszel env line %q not allowed", l)
				}
			}
		}
	}
	return h.checkLinks(root, p)
}

func (h *Helper) checkDropIn(unit, body string) error {
	var want string
	switch {
	case unit == Ser2netUnit:
		want = ser2netDropIn(path.Join(h.BaseDir, "ser2net", "ser2net.yaml"))
	case isNUTDropInUnit(unit):
		want = nutDropIn(path.Join(h.BaseDir, "nut"))
	case unit == BeszelUnit:
		want = beszelDropIn(path.Join(h.BaseDir, "beszel", "beszel-agent.env"))
	default:
		return fmt.Errorf("no drop-in may be written for %s", unit)
	}
	if body != want {
		return fmt.Errorf("drop-in for %s is not the one roomnode generates", unit)
	}
	return nil
}

var (
	companionContainerRe = regexp.MustCompile(`(?m)^ExecStart=/usr/bin/(docker|podman) run --rm --name roomnode-companion .* (\S+)$`)
	companionBinaryRe    = regexp.MustCompile(`(?m)^ExecStart=(\S+) --admin-port ([0-9]+) --admin-address (\S+) --config-dir \S+$`)
)

// checkUnitBody accepts only the unit bodies the add-ons render: USB/IP is
// fixed; Companion is re-rendered from the settings in its ExecStart line.
func (h *Helper) checkUnitBody(unit, body string) error {
	switch unit {
	case USBIPUnit:
		if body == usbipUnitBody {
			return nil
		}
	case CompanionUnit:
		data := path.Join(h.BaseDir, "companion", "data")
		if m := companionContainerRe.FindStringSubmatch(body); m != nil {
			s := CompanionSettings{Runtime: "container", Engine: m[1], Image: m[2]}
			if imageRe.MatchString(s.Image) && companionUnit(s, data) == body {
				return nil
			}
		}
		if m := companionBinaryRe.FindStringSubmatch(body); m != nil {
			port, _ := strconv.Atoi(m[2])
			s := CompanionSettings{Runtime: "binary", Binary: m[1], AdminPort: port, AdminAddress: m[3]}
			if validAbsPath("binary", s.Binary) == nil && validPort("admin_port", port) == nil &&
				validHost("admin_address", s.AdminAddress) == nil && companionUnit(s, data) == body {
				// Never trust a launcher under the add-on dir: the Companion
				// container writes there as root.
				if rel, err := filepath.Rel(h.BaseDir, s.Binary); err == nil && !strings.HasPrefix(rel, "..") {
					return fmt.Errorf("companion binary must not be under %s", h.BaseDir)
				}
				if err := h.TrustedBinary(s.Binary); err != nil {
					return fmt.Errorf("companion binary: %w", err)
				}
				return nil
			}
		}
	}
	return fmt.Errorf("unit %s is not one roomnode generates", unit)
}

// rootOwnedPath requires p (after resolving symlinks) and every directory
// above it to be owned by root and not writable by group or others, so the
// roomnode user can't have put it there.
func rootOwnedPath(p string) error {
	res, err := filepath.EvalSymlinks(p)
	if err != nil {
		return err
	}
	for cur := res; ; cur = filepath.Dir(cur) {
		fi, err := os.Stat(cur)
		if err != nil {
			return err
		}
		uid, ok := fileOwner(fi)
		if !ok || uid != 0 || fi.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%s must be owned by root and not group/world-writable", cur)
		}
		if cur == filepath.Dir(cur) {
			return nil
		}
	}
}
