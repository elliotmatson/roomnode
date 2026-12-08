# Wiring the fleet client into roomnoded

`internal/fleet` is the device side of the orchestrator. `cmd/roomnoded/main.go`
should construct one `*fleet.Client`, register it as the `"fleet"` config
section, and run it in a goroutine.

```go
import (
	"context"
	"os/exec"

	"github.com/elliotmatson/roomnode/internal/fleet"
)

// after the config store (st) and source manager (mgr) exist:
fc := fleet.New(fleet.Options{
	// Writable state dir; the credential (device id + API key) lives here, mode 0600.
	CredentialPath: filepath.Join(*stateDir, "fleet-credential.json"), // e.g. /var/lib/roomnode
	Store:          st,      // anything with Export() (json.RawMessage, error) and Import(json.RawMessage) error
	Version:        version, // roomnode OS/agent version string
	Updater: fleet.RAUCUpdater{ // or omit / fleet.NoUpdater{} until RAUC images exist
		Reboot: func() { exec.Command("systemctl", "reboot").Run() },
	},
	CurrentSource: func() string { return mgr.Status().Current }, // adapt to the sources API
	Addons:        func() map[string]string { return addons.States() }, // name -> "running"/"stopped"/"error: …"; nil if no add-on manager yet
	Logger:        log,
})
st.Register(fc) // however the store registers config.Sections; fc implements config.Section + config.Schema
go fc.Run(ctx)  // blocks until ctx is cancelled; idle while settings.enabled is false
```

Notes for the lead:

- **Section** `"fleet"` settings: `enabled`, `url`, `enrollment_token` (password),
  `ca_cert` (PEM text, optional), `pin_sha256` (hex SHA-256 of the server cert's
  SubjectPublicKeyInfo, optional). `Set` wakes the loop immediately, so enabling
  it in the dashboard enrolls right away. `Get` returns the token unmasked so the
  store can persist it; the dashboard should mask `password` fields.
- **Order:** the store should call `fc.Set(saved fleet section)` before or after
  `Run` starts — both work.
- **ConfigStore.Import** receives the merged desired document *minus* the
  `"fleet"` key (the orchestrator can't change its own connection settings).
  Each pushed section is first laid over the section's current (public)
  settings, so a layer that sets a few keys leaves the others alone; password
  fields left out keep their stored value. Import must be all-or-nothing per
  document or at least report errors. On error the client reports it to the
  orchestrator (`ConfigApplied.error`) and shows `config_error` in its status,
  but keeps heartbeating at the normal interval and still installs updates; it
  doesn't pull that version again until the orchestrator sends a new one.
  `Export` is not used yet (reserved for "upload current device config").
- **Updater**: `RAUCUpdater` refuses non-https bundle URLs and runs
  `rauc install -- <bundle_url>`. The result is posted to the orchestrator, then
  `AfterInstall` calls `Reboot`. After the reboot the heartbeat's `os_version`
  (IMAGE_VERSION from /usr/lib/os-release) is the release's version. roomnoded
  sets it only when /etc/rauc/system.conf exists; a device with an updater
  advertises the `os_update` capability. `NoUpdater` (the default) fails every
  update with `ErrUpdatesNotConfigured`.
- **Credential**: the client drops its credential only after the orchestrator
  itself (a 401 with its JSON `{"error": "...credential"}` body, not a proxy's)
  has rejected it 3 times over at least 3 minutes. The file is kept until a new
  enrollment replaces it, and the old key is still tried meanwhile. The
  enrollment token is cleared from the settings once used.
- **Status()** gives `enabled`, `enrolled`, `device_id`, `config_version`,
  `last_error`, `last_contact`, and when they apply `config_error`,
  `credential_rejected` and `warning` (an http:// URL) for the dashboard.
- IPs default to all non-loopback, non-link-local interface addresses; model is
  read from devicetree/DMI. Override with `Options.IPs` / `Options.Model`.
- The applied config version is kept in memory, so after an agent restart the
  client re-pulls and re-imports the desired config once (Import must be
  idempotent, which `config.Section.Set` already requires).

## Remote control (command channel)

When the orchestrator advertises the `commands` and `schema` features, the
client also long-polls for commands and reports its settings schema. Each
hook is optional; a nil hook makes the device report it can't do that, and the
orchestrator greys the control out.

```go
fc := fleet.New(fleet.Options{
	// ...as above...
	Screen:       func() fleetapi.Screen { ... },   // signal, resolution, frame rate, AirPlay state
	ListSources:  func() []fleetapi.Source { ... }, // names + kinds for the source tiles
	SelectSource: mgr.Select,
	Identify:     dm.Identify,                      // func(ctx, d) error: show the device name for d (args {"seconds"}: default 15, 5..120)
	Restart:      func() error { stop(); return nil },              // clean exit; systemd restarts
	Reboot:       func() error { return exec.Command("systemctl", "reboot").Run() },
	Snapshot:     nil,                              // func(ctx) ([]byte, error): small JPEG/PNG of the screen; "no screen connected" error -> status display "none"
	Sections:     cfg,                              // *store.Store: schemas + set_section
})
```

- **Restart / Reboot** run once every command in the batch has run and been
  acknowledged (~300 ms after), so the
  orchestrator sees the acknowledgement.
- **Sections**: every section but `fleet` is reported with its `config.Field`
  schema and current `Get()` values, secrets masked (password fields, and
  secret-looking keys of sections without a schema). It is re-sent only when
  its hash changes. `set_section` overlays the sent values on `Get()` the way
  the dashboard form does: password keys are dropped first and a masked or
  empty password is skipped, so the section's `Set` (which decodes over its
  current values) keeps the stored secret. `Set` validates; its error is
  reported back to the admin.
- **Snapshot** is called only while an admin has the room open (every
  `preview_seconds`, default 4 s) or on a `preview` command, with a 10 s
  timeout. Return a JPEG or PNG up to 2 MiB; keep it small (e.g. 640 px wide).
