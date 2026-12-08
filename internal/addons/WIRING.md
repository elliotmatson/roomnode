# Wiring add-ons into roomnoded

Owned by `internal/addons`. This file says exactly what `cmd/roomnoded/main.go`
should add. Nothing in `internal/config`, `internal/sources` or
`internal/birddog` needs to change.

## Imports

```go
import (
	"context"

	"github.com/elliotmatson/roomnode/internal/addons"
	"github.com/elliotmatson/roomnode/internal/addons/ndi"
)
```

## 1. Add-on sections (Companion, Satellite, USB/IP, ser2net, NUT, Tailscale, Beszel)

```go
ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
defer stop()

env := addons.DefaultEnv() // /var/lib/roomnode/addons, /run/systemd/system, real systemctl
env.Log = log
addonSections := addons.All(env)

// MUST run before stored settings are loaded/Set: an existing, enabled
// satellite.service or beszel-agent.service becomes "enabled, manage_config=false"
// so roomnode reports it and never stops or rewrites it. Read-only.
addons.AdoptAll(ctx, addonSections)

for _, s := range addonSections {
	store.Register(s) // whatever the config store's registration call is
}
```

Optional flags (if the lead wants them):

```go
addonDir := flag.String("addon-dir", "/var/lib/roomnode/addons", "writable dir for add-on config")
unitDir  := flag.String("unit-dir", "/run/systemd/system", "where generated units and drop-ins go")
// env.BaseDir, env.UnitDir = *addonDir, *unitDir
```

Notes for the store:

- `Set` blocks while it runs systemctl (bounded to 3 minutes; `tailscale up`
  uses `--timeout=60s`). Call it off the HTTP handler goroutine if that matters.
- If the store has **no** saved entry for a section, don't call `Set` at all.
  Calling `Set({})` is also safe: for adopted units it changes nothing.
- Units and drop-ins live in `/run`, which is empty after a reboot. The store
  must call `Set` with every saved section at startup; that rewrites them.
- `Get` returns real values **including secrets** (Tailscale auth key,
  Beszel token, NUT passwords) so the store can persist them. Dashboard and
  orchestrator reads should use `Public()` (any section with
  `interface{ Public() any }`), which replaces secrets with `"********"`;
  posting that placeholder back to `Set` keeps the stored secret, so the
  whole form can be posted. Protect the on-disk store (0600).
- List-valued fields with Field type `"text"` (`devices`, `ports`,
  `advertise_tags`, `listen`, `users`) accept a JSON array **or** a string
  (one item per line; NUT `users` takes a JSON string). `Get` always returns arrays.

## 2. NDI runtime section

```go
ndiRuntime := ndi.New("/var/lib/roomnode/addons/ndi", nil) // nil = real HTTPS downloader
store.Register(ndiRuntime)
```

Nothing downloads until the user sets `accept_license: true`. The library is
installed into `ndiRuntime.LibraryDir()` (`.../ndi/lib`). Whatever starts the
NDI player should export `NDI_RUNTIME_DIR_V6=<LibraryDir>` (or put it on
`LD_LIBRARY_PATH`). On shutdown, `ndiRuntime.Wait()` waits for an in-flight
download.

## 3. NDI discovery → sources.Manager and BirdDog `/refresh`

Replace the static `-ndi` handling with:

```go
disc := ndi.NewDiscovery(ndi.MDNSBrowser{}, mgr.SetNDISources, log)
if *ndiSources != "" {
	disc.Static = strings.Split(*ndiSources, ",") // still listed even when not discovered
}
go disc.Run(ctx) // browses now, then every 30s; sources age out after 2 min unseen

srv := birddog.New(dev, mgr, birddog.Hooks{
	Refresh: disc.Refresh, // non-blocking; triggers an immediate browse
	Reboot:  /* unchanged */,
}, log)
```

`SetNDISources` gets the full sorted list (discovered plus static) on every
change and once after the first browse.

## Unit names

| Section | Unit | Kind |
| --- | --- | --- |
| `companion` | `roomnode-companion.service` | generated in `/run/systemd/system`, start/stop |
| `satellite` | `satellite.service` | existing/packaged, enable/disable --now, adoptable |
| `usbip` | `roomnode-usbipd.service` | generated, start/stop; `usbip bind/unbind` |
| `ser2net` | `ser2net.service` | packaged, drop-in points it at our YAML |
| `nut` | `nut-server.service` | packaged, drop-ins set `NUT_CONFPATH` |
| `tailscale` | `tailscaled.service` | packaged; `tailscale up --reset ...` |
| `beszel` | `beszel-agent.service` | existing, adoptable; optional `EnvironmentFile` drop-in |
