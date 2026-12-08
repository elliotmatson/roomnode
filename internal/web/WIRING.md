# Wiring: store, auth and web dashboard

`internal/store`, `internal/auth` and `internal/web` use only the standard
library (no go.mod changes). Wire them into `cmd/roomnoded/main.go` like this:

```go
import (
	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/store"
	"github.com/elliotmatson/roomnode/internal/web"
)

var (
	webAddr    = flag.String("web", web.DefaultAddr, "dashboard listen address")              // ":80"
	configPath = flag.String("config", store.DefaultPath, "device config file (writable data partition)") // /var/lib/roomnode/config.json
	secureCookies = flag.Bool("secure-cookies", false, "mark session cookies Secure (set when TLS terminates at a proxy)")
)

// after mgr := sources.NewManager(...):
authn := auth.New(log)
authn.ForceSecureCookies = *secureCookies

cfg := store.New(*configPath, log)
// Register auth plus every other feature's config.Section, BEFORE Load.
if err := cfg.Register(authn /*, displaySection, satelliteSection, nutSection, ... */); err != nil {
	log.Error("config register", "err", err); os.Exit(1)
}
// Load calls Set on each section. A rejected section keeps its defaults and
// its stored value is preserved in the file; log and carry on.
if err := cfg.Load(); err != nil {
	log.Warn("config load", "err", err)
}

dash, err := web.New(web.Options{
	Store:   cfg,
	Auth:    authn,
	Sources: mgr,
	Device: func() web.DeviceInfo {
		return web.DeviceInfo{Hostname: host, Rows: []web.InfoRow{
			{Label: "Version", Value: version},
			// IP addresses, model, uptime... as available
		}}
	},
	Identify:       nil,          // func() error; nil hides the button
	AirPlay:        dm.AirPlay,   // func() display.AirPlayInfo for the overview card
	Screen:         (&screen.Capturer{}).Capture, // GET /api/screen.jpg preview
	RestartDisplay: mgr.Restart,  // System > Restart > Restart display
	Reboot:         reboot,       // System > Restart > Reboot (systemctl reboot)
	RefreshSources: disc.Refresh, // Display > NDI > Look again
	Log:            log,
})
if err != nil { log.Error("dashboard", "err", err); os.Exit(1) }

go func() {
	log.Info("dashboard listening", "addr", *webAddr)
	if err := http.ListenAndServe(*webAddr, dash.Handler()); err != nil {
		log.Error("dashboard stopped", "err", err); os.Exit(1)
	}
}()

// Optional: react to config changes (orchestrator pushes, dashboard edits).
changes, _ := cfg.Subscribe()
go func() { for c := range changes { log.Info("config changed", "section", c.Section) } }()
```

Notes for the lead:

- The auth `config.Section` (name `"auth"`) **must** be registered in the
  store; `web.New` errors otherwise. First-run setup writes the password
  through `store.Set("auth", {"password": ...})` so it is persisted.
- Sections whose persisted form differs from `Get()` (secrets) can implement
  `store.Persister` (`Persist() any`). Auth does: `Get()` never returns the
  password hash; the file (mode 0600) does.
- Port 80 needs `CAP_NET_BIND_SERVICE` (or root) in the systemd unit.
- The data directory is created (0700) on first write if missing.
- JSON API needs a dashboard session cookie and `X-CSRF-Token` (from
  `GET /api/session`) on PUT/POST. Orchestrator machine auth is a TODO.
- Devices sign in with the local admin password only. `auth.AllowOIDC` is
  false by default, so OIDC keys in old configs are ignored and dropped.
- Every settings page is an HTML form built from `config.Field` by
  `internal/ui` (no JSON editing). Fields can set `Group` to land on a
  Display sub-page (`/display/{group}`); add-on sections appear under
  Services (`/settings/{name}`).
- `GET /api/overview` feeds the overview page's live refresh;
  `?services=0` skips the slower add-on status calls.
