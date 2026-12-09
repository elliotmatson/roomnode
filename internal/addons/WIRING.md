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
// beszel-agent.service becomes "enabled, manage_config=false" so roomnode
// reports it and never stops or rewrites it. Read-only.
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

### Running unprivileged: the root helper

roomnoded runs as the `roomnode` user (it shares the sway session), but
applying add-ons needs root. `main.go` therefore has
`-addon-helper /run/roomnode-helper/helper.sock`; with it set, the Env comes
from `addons.HelperEnv(ctx, socket)`, whose `Services`, `Run` and `FS` are a
`HelperClient` that sends every call to `cmd/roomnode-helper`
(`deploy/display/roomnode-helper.service`, root). With the flag empty,
roomnoded applies changes itself, which only works as root (dev, or a
root-run agent).

The helper keeps add-on config in its own `/var/lib/roomnode-addons`
(root-owned, so `roomnode` can't plant symlinks there), and `HelperEnv` takes
`BaseDir`/`UnitDir` from the helper, so `-addon-dir` then only places the NDI
runtime (`<addon-dir>/ndi`, written by roomnoded itself).

The helper (`helper.go`) is not a root shell. It serves only uid 0 and the
`-user` uid (SO_PEERCRED; LOCAL_PEERCRED on macOS), and allows only:

| Kind | Allowed |
| --- | --- |
| systemctl | `daemon-reload`; enable/disable/start/stop/restart/show for the seven units below |
| commands | `usbip bind\|unbind -b <busid>`, `usbip list -l` / `-p -l`; `tailscale up` with only `--reset --timeout=60s --accept-routes= --hostname= --advertise-tags= --login-server= --auth-key=file:<addon-dir>/tailscale/authkey` (each validated), `tailscale down`, `tailscale status --json --peers=false`; version probes `usbip version`, `tailscale version`, `upsd -V`, `ser2net -v` |
| files under `<addon-dir>` | `nut/{nut.conf,ups.conf}` 0644, `nut/{upsd.conf,upsd.users}` 0640 group nut, `ser2net/ser2net.yaml` 0644, `tailscale/authkey` 0600, `beszel/beszel-agent.env` 0600 (only `KEY/LISTEN/HUB_URL/TOKEN` lines) |
| files under `<addon-dir>` (Satellite) | `satellite/satellite-config.json` 0644, only the keys roomnode renders |
| files under the unit dir | `roomnode-usbipd.service`, `roomnode-companion.service` and `roomnode-satellite.service` (0644, body must be exactly what the add-on renders), `<unit>.d/roomnode.conf` drop-ins (write: only the exact ser2net/NUT/Beszel drop-ins; read/remove: any add-on unit) |
| downloads | `install` / `install-status` with an add-on name (`companion`, `satellite`) and a choice of build (`Want`: channel and version, never a URL): the helper fetches the release pinned in `release.go`, or looks the build up itself in Bitfocus's stable or beta list and downloads it only from Bitfocus's hosts over HTTPS, for its own CPU |

Paths must be clean and absolute; no directory between the allowed root and
the file may be a symlink, and the file itself must be a regular file.

### Companion and Satellite downloads

Neither is in the image. Turning one on makes `apply` call
`Env.Installer.Install(name)` (the helper's, through `HelperClient`), which
returns at once and downloads in the background: the pinned archive is
checked against its SHA-256 and size, unpacked with limits (3 GiB, 50,000
files; no absolute paths, `..`, links out of the tree, hard links or device
nodes; setuid bits dropped) into `<addon-dir>/<name>/<version>`, and
`<addon-dir>/<name>/current` is pointed at it. The unit has
`ConditionPathExists=` on the program, so it doesn't run before then; the
installer restarts it when the download is done (if its unit file is there,
i.e. the add-on is on). Status shows the download (`Status.Download`).
Changing a pin installs the new version on the next apply, then removes the
old one.

The Version setting (`ReleaseChoice`, in `channels.go`) can instead follow
Bitfocus's stable or beta channel, newest or a particular build. Those have
no published checksum, so they are trusted as far as HTTPS to Bitfocus: the
helper reads `api.bitfocus.io` and accepts only `.tar.gz` archives on
`cf-pub.bitfocus.io` or `s4.bitfocus.io`. `<addon-dir>/<name>/install.json`
records the installed build's channel. "Newest" keeps the build installed
when it was chosen; with "Update automatically" roomnoded asks for newer
builds every half hour between 2 and 5 a.m. (`RunAutoUpdates`).

Both units run as `DynamicUser=` in the `roomnode-surfaces` group
(`deploy/addons/rootfs`: sysusers.d and a udev rule for control surfaces),
with their own settings in `StateDirectory=` (`/var/lib/private/roomnode-*`).

Companion and Satellite can't both be on (they share the Stream Decks). Each
implements `store.DocValidator`, so `store.Set` and `store.Import` refuse a
change that would leave both on before applying anything.

Adding an add-on, unit, command or file means adding it to the allowlist in
`helper.go` too, or it will fail with "not allowed" when run unprivileged.

Notes for the store:

- `Set` blocks while it runs systemctl (bounded to 3 minutes; `tailscale up`
  uses `--timeout=60s`). Call it off the HTTP handler goroutine if that matters.
  `Get`, `Public` and `Status` don't wait for it: they return the previous
  settings until the apply is done.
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
| `companion` | `roomnode-companion.service` | generated in `/run/systemd/system`, start/stop; program downloaded on enable |
| `satellite` | `roomnode-satellite.service` | generated, start/stop; program downloaded on enable |
| `usbip` | `roomnode-usbipd.service` | generated, start/stop; `usbip bind/unbind` |
| `ser2net` | `ser2net.service` | packaged, drop-in points it at our YAML |
| `nut` | `nut-server.service` | packaged, drop-ins set `NUT_CONFPATH` |
| `tailscale` | `tailscaled.service` | packaged; `tailscale up --reset ...` |
| `beszel` | `beszel-agent.service` | existing, adoptable; optional `EnvironmentFile` drop-in |
