// roomnode-orchestrator manages a fleet of roomnode devices.
//
// Configuration comes from flags, each with an environment-variable fallback:
//
//	ROOMNODE_LISTEN              listen address (default :8443)
//	ROOMNODE_DATA                data directory for the SQLite DB and content (default ./data)
//	ROOMNODE_PUBLIC_URL          how admins reach the UI, e.g. https://roomnode.example.ts.net
//	                             (sets the sign-in callback and makes cookies Secure when https)
//	ROOMNODE_ADMIN_PASSWORD      admin password (or ROOMNODE_ADMIN_PASSWORD_FILE, e.g. a Docker secret);
//	                             optional when single sign-on is set, and then a break-glass login
//	ROOMNODE_TLS_CERT / _KEY     serve HTTPS when both are set (otherwise HTTP; put a TLS proxy in front)
//
// Single sign-on (OpenID Connect), on when ROOMNODE_OIDC_ISSUER is set:
//
//	ROOMNODE_OIDC_ISSUER              issuer URL, e.g. https://accounts.google.com
//	ROOMNODE_OIDC_CLIENT_ID           client ID
//	ROOMNODE_OIDC_CLIENT_SECRET       client secret (or ROOMNODE_OIDC_CLIENT_SECRET_FILE)
//	ROOMNODE_OIDC_REDIRECT_URL        default ROOMNODE_PUBLIC_URL + /ui/auth/callback
//	ROOMNODE_OIDC_ALLOWED_EMAILS      comma-separated e-mail addresses allowed in
//	ROOMNODE_OIDC_ALLOWED_DOMAINS     comma-separated e-mail domains allowed in
//	ROOMNODE_OIDC_ALLOWED_GROUPS      comma-separated groups allowed in (from the groups claim)
//	ROOMNODE_OIDC_GROUPS_CLAIM        claim holding groups (default "groups")
//	ROOMNODE_OIDC_ALLOW_ALL           "true": anyone the provider authenticates (use with care)
//	ROOMNODE_OIDC_PROVIDER_NAME       shown on the button ("Sign in with ...")
//	ROOMNODE_OIDC_SCOPES              default "openid email profile"
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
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

func list(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t' })
}

// secret reads NAME, or the file named by NAME_FILE.
func secret(name string) (string, error) {
	if f := os.Getenv(name + "_FILE"); f != "" {
		b, err := os.ReadFile(f)
		return strings.TrimSpace(string(b)), err
	}
	return os.Getenv(name), nil
}

func main() {
	var (
		listen    = flag.String("listen", env("ROOMNODE_LISTEN", ":8443"), "listen address")
		data      = flag.String("data", env("ROOMNODE_DATA", "./data"), "data directory")
		publicURL = flag.String("public-url", env("ROOMNODE_PUBLIC_URL", ""), "URL admins use to reach the orchestrator")
		pwFile    = flag.String("admin-password-file", env("ROOMNODE_ADMIN_PASSWORD_FILE", ""), "file holding the admin password")
		tlsCert   = flag.String("tls-cert", env("ROOMNODE_TLS_CERT", ""), "TLS certificate (PEM)")
		tlsKey    = flag.String("tls-key", env("ROOMNODE_TLS_KEY", ""), "TLS key (PEM)")
		poll      = flag.Int("poll-seconds", 30, "heartbeat interval suggested to devices")
	)
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	fail := func(msg string, args ...any) {
		log.Error(msg, args...)
		os.Exit(1)
	}

	pw := os.Getenv("ROOMNODE_ADMIN_PASSWORD")
	if *pwFile != "" {
		b, err := os.ReadFile(*pwFile)
		if err != nil {
			fail("read admin password file", "err", err)
		}
		pw = strings.TrimSpace(string(b))
	}

	var oidc *server.OIDCConfig
	if iss := os.Getenv("ROOMNODE_OIDC_ISSUER"); iss != "" {
		cs, err := secret("ROOMNODE_OIDC_CLIENT_SECRET")
		if err != nil {
			fail("read OIDC client secret file", "err", err)
		}
		all, _ := strconv.ParseBool(os.Getenv("ROOMNODE_OIDC_ALLOW_ALL"))
		oidc = &server.OIDCConfig{
			Issuer:         iss,
			ClientID:       os.Getenv("ROOMNODE_OIDC_CLIENT_ID"),
			ClientSecret:   cs,
			RedirectURL:    os.Getenv("ROOMNODE_OIDC_REDIRECT_URL"),
			Scopes:         list(os.Getenv("ROOMNODE_OIDC_SCOPES")),
			ProviderName:   os.Getenv("ROOMNODE_OIDC_PROVIDER_NAME"),
			AllowedEmails:  list(os.Getenv("ROOMNODE_OIDC_ALLOWED_EMAILS")),
			AllowedDomains: list(os.Getenv("ROOMNODE_OIDC_ALLOWED_DOMAINS")),
			AllowedGroups:  list(os.Getenv("ROOMNODE_OIDC_ALLOWED_GROUPS")),
			GroupsClaim:    os.Getenv("ROOMNODE_OIDC_GROUPS_CLAIM"),
			AllowAll:       all,
		}
	}
	if pw == "" && oidc == nil {
		fail("set ROOMNODE_ADMIN_PASSWORD (or _FILE), single sign-on (ROOMNODE_OIDC_ISSUER ...), or both")
	}
	if err := os.MkdirAll(*data, 0o755); err != nil {
		fail("data dir", "err", err)
	}

	srv, err := server.New(server.Options{
		DBPath:        filepath.Join(*data, "orchestrator.db"),
		ContentDir:    filepath.Join(*data, "content"),
		AdminPassword: pw,
		PublicURL:     *publicURL,
		OIDC:          oidc,
		PollSeconds:   *poll,
		Logger:        log,
	})
	if err != nil {
		fail("start", "err", err)
	}
	defer srv.Close()

	// No WriteTimeout: devices hold the command channel open (long-poll).
	hs := &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()

	log.Info("orchestrator listening", "addr", *listen, "tls", *tlsCert != "", "sso", oidc != nil, "password", pw != "")
	if *tlsCert != "" && *tlsKey != "" {
		err = hs.ListenAndServeTLS(*tlsCert, *tlsKey)
	} else {
		err = hs.ListenAndServe()
	}
	if err != nil && err != http.ErrServerClosed {
		fail("server stopped", "err", err)
	}
}
