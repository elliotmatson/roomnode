// roomnode-orchestrator manages a fleet of roomnode devices.
//
// Configuration comes from flags, each with an environment-variable fallback:
//
//	ROOMNODE_LISTEN              listen address (default :8443)
//	ROOMNODE_DATA                data directory for the SQLite DB and content (default ./data)
//	ROOMNODE_ADMIN_PASSWORD      admin password (or ROOMNODE_ADMIN_PASSWORD_FILE, e.g. a Docker secret)
//	ROOMNODE_TLS_CERT / _KEY     serve HTTPS when both are set (otherwise HTTP; put a TLS proxy in front)
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/elliotmatson/roomnode/orchestrator/server"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	var (
		listen  = flag.String("listen", env("ROOMNODE_LISTEN", ":8443"), "listen address")
		data    = flag.String("data", env("ROOMNODE_DATA", "./data"), "data directory")
		pwFile  = flag.String("admin-password-file", env("ROOMNODE_ADMIN_PASSWORD_FILE", ""), "file holding the admin password")
		tlsCert = flag.String("tls-cert", env("ROOMNODE_TLS_CERT", ""), "TLS certificate (PEM)")
		tlsKey  = flag.String("tls-key", env("ROOMNODE_TLS_KEY", ""), "TLS key (PEM)")
		poll    = flag.Int("poll-seconds", 30, "heartbeat interval suggested to devices")
	)
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	pw := os.Getenv("ROOMNODE_ADMIN_PASSWORD")
	if *pwFile != "" {
		b, err := os.ReadFile(*pwFile)
		if err != nil {
			log.Error("read admin password file", "err", err)
			os.Exit(1)
		}
		pw = strings.TrimSpace(string(b))
	}
	if pw == "" {
		log.Error("set ROOMNODE_ADMIN_PASSWORD or ROOMNODE_ADMIN_PASSWORD_FILE")
		os.Exit(1)
	}
	if err := os.MkdirAll(*data, 0o755); err != nil {
		log.Error("data dir", "err", err)
		os.Exit(1)
	}

	srv, err := server.New(server.Options{
		DBPath:        filepath.Join(*data, "orchestrator.db"),
		ContentDir:    filepath.Join(*data, "content"),
		AdminPassword: pw,
		PollSeconds:   *poll,
		Logger:        log,
	})
	if err != nil {
		log.Error("start", "err", err)
		os.Exit(1)
	}
	defer srv.Close()

	hs := &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()

	log.Info("orchestrator listening", "addr", *listen, "tls", *tlsCert != "")
	if *tlsCert != "" && *tlsKey != "" {
		err = hs.ListenAndServeTLS(*tlsCert, *tlsKey)
	} else {
		err = hs.ListenAndServe()
	}
	if err != nil && err != http.ErrServerClosed {
		log.Error("server stopped", "err", err)
		os.Exit(1)
	}
}
