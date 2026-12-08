# Wiring the display manager into roomnoded

`display.Manager` replaces `display.Command` (the switch-script prototype)
as the `sources.Switcher`. It is also the `config.Section` named `"display"`
(and implements `config.Schema`).

```go
import (
	"context"
	"os/signal"
	"syscall"

	"github.com/elliotmatson/roomnode/internal/display"
	"github.com/elliotmatson/roomnode/internal/sources"
)

ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
defer stop()

dm := display.New(display.Options{Log: log})
// Optional, before Start: apply stored settings (the config store calls
// dm.Set again whenever the dashboard changes them).
//   if raw, ok := store["display"]; ok { if err := dm.Set(raw); err != nil { log.Error(...) } }

mgr := sources.NewManager(dm)        // dm is the Switcher
if *ndiSources != "" {
	mgr.SetNDISources(strings.Split(*ndiSources, ","))
}
dm.Attach(mgr)                       // status (connected/res/fps) + source list
if err := dm.Start(ctx); err != nil { // serves 127.0.0.1:6791, starts AirPlay + Idle
	log.Error("display", "err", err)
	os.Exit(1)
}
// register dm with the config store / dashboard as a config.Section
```

Order matters: `Attach` before `Start`; call `Attach` outside any
`sources.Manager` lock (normal in main). Keep the `-switch` flag only if you
want the script fallback, e.g. `-switch native` (default) → `display.New`,
anything else → `display.Command{Path: ...}`.

Options (all optional):

| Option | Default | Notes |
| --- | --- | --- |
| `RuntimeDir` | `$XDG_RUNTIME_DIR` or `/run/user/<uid>` | where sway's socket and the Wayland display live |
| `StateDir` | `/var/lib/roomnode` | Chromium profiles `chromium-<kind>` |
| `PagesAddr` | `127.0.0.1:6791` | Idle/Slides pages for the kiosk browser |
| `Compositor`, `Players`, `Now` | real sway / real players / `time.Now` | test seams |

`dm.Handler()` is also exported if you'd rather mount `/idle/` and
`/slides/` on another server (Start still opens `PagesAddr`).

Behaviour notes for the lead:

- `Show` returns an error (and the selection stays put) only when the
  selected source's player can't start, e.g. NDI with no
  `ndi_viewer_cmd` (`players.ErrNotConfigured`). sway being down is not an
  error: layout is re-applied when sway (re)connects.
- `sources.Status.Current` stays the operator's selection; `Connected`,
  `Resolution`, `FrameRate` describe what is actually on screen (e.g. the
  AirPlay stream while AirPlay overrides Web). The display section's
  `Status()` reports `selected`, `showing` and the rule that decided it.
- `Restart()` restarts all players. It does not restart sway.
- No changes were made to `internal/sources`.
