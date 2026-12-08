// roomnode-helper applies add-on changes for roomnoded.
//
// roomnoded runs as the unprivileged roomnode user so it can share the sway
// session, but enabling or reconfiguring an add-on writes units into
// /run/systemd/system, writes config files and runs systemctl, usbip and
// tailscale. This root service does those things on roomnoded's behalf over
// a unix socket (root:roomnode, 0660), and only the exact operations the
// add-ons need: see internal/addons/helper.go.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/elliotmatson/roomnode/internal/addons"
)

func main() {
	var (
		socket   = flag.String("socket", addons.DefaultHelperSocket, "unix socket to listen on")
		baseDir  = flag.String("addon-dir", addons.DefaultHelperBaseDir, "root-owned dir for add-on config (not under a roomnode-writable dir)")
		unitDir  = flag.String("unit-dir", "/run/systemd/system", "where generated units and drop-ins go")
		userName = flag.String("user", "roomnode", "the only non-root user allowed to connect; the socket's group")
		extra    = flag.String("allow-file", addons.SatelliteDefaultConfig, "comma-separated extra files (mode 0644) add-ons may write; empty for none")
	)
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	fail := func(msg string, err error) {
		log.Error(msg, "err", err)
		os.Exit(1)
	}
	if os.Geteuid() != 0 {
		log.Warn("roomnode-helper is not running as root; add-on changes will fail")
	}

	u, err := user.Lookup(*userName)
	if err != nil {
		fail("look up user", err)
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)

	if err := os.MkdirAll(*baseDir, 0o755); err != nil {
		fail("add-on dir", err)
	}
	if err := os.MkdirAll(*unitDir, 0o755); err != nil {
		fail("unit dir", err)
	}
	var extras []string
	for _, f := range strings.Split(*extra, ",") {
		if f = strings.TrimSpace(f); f != "" {
			extras = append(extras, f)
		}
	}

	if err := os.MkdirAll(filepath.Dir(*socket), 0o755); err != nil {
		fail("socket dir", err)
	}
	_ = os.Remove(*socket)
	// Create the socket with no access, then hand it to root:<user> 0660.
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", *socket)
	syscall.Umask(old)
	if err != nil {
		fail("listen", err)
	}
	if err := os.Chown(*socket, 0, gid); err != nil {
		fail("chown socket", err)
	}
	if err := os.Chmod(*socket, 0o660); err != nil {
		fail("chmod socket", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	h := &addons.Helper{
		BaseDir: *baseDir, UnitDir: *unitDir, ExtraFiles: extras,
		AllowUID: uid, Log: log,
	}
	log.Info("roomnode-helper listening", "socket", *socket, "uid", uid, "addon_dir", *baseDir, "unit_dir", *unitDir)
	if err := h.Serve(ctx, ln); err != nil {
		fail("serve", err)
	}
	_ = os.Remove(*socket)
}
