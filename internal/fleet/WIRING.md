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
  Import must be all-or-nothing per document or at least report errors; on error
  the client reports `config_error` to the orchestrator and retries with backoff.
  `Export` is not used yet (reserved for "upload current device config").
- **Updater**: `RAUCUpdater` runs `rauc install <bundle_url>`, then calls `Reboot`
  in a goroutine. Success is reported before the reboot; the orchestrator also
  sees the new `version` on the next heartbeat. `NoUpdater` (the default) fails
  every update with `ErrUpdatesNotConfigured`, which the orchestrator records as a
  failed install (and counts toward the rollout's halt threshold).
- **Status()** gives `enabled`, `enrolled`, `device_id`, `config_version`,
  `last_error`, `last_contact` for the dashboard.
- IPs default to all non-loopback, non-link-local interface addresses; model is
  read from devicetree/DMI. Override with `Options.IPs` / `Options.Model`.
- The applied config version is kept in memory, so after an agent restart the
  client re-pulls and re-imports the desired config once (Import must be
  idempotent, which `config.Section.Set` already requires).
