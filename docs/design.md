# Design

roomnode uses the same design system as the other projects (the Mesquite Labs device-UI rules, from the
`mesquite-labs/brand` repository): its colour tokens, Archivo and Mesquite Mono, its controls, icon rules and
writing style. It does **not** use the Mesquite Labs logo, mark or wordmark; roomnode has its own name and mark.

## Where things are

| What | Where |
|---|---|
| Tokens, fonts, interface icons (vendored, v1.2.0) | `internal/ui/static/brand/`, updated with `scripts/update-brand.sh [tag]` |
| Shared look (dashboard and orchestrator) | `internal/ui/static/roomnode.css`, which maps its own variable names onto the tokens |
| Dashboard and orchestrator additions | `internal/web/static/app.css`, `orchestrator/server/static/orchestrator.css` |
| TV screens (idle, setup, AirPlay code, identify, test pattern) | `internal/display/idle.html`, `testpattern.html`; fonts served at `/brand/` |
| Boot splash | `image/splash` draws `splash.png` (run it after changing the mark or colours) |
| Favicon | `internal/ui/static/favicon.svg` |

## The mark

A screen on a stand that forks at 45° into two pads, drawn to the design system's icon rules: a 24-unit grid, one
2-unit round stroke, 45° and 90° angles, small rings as pads. Ink in `ink` (or caliche on dark), pads in `accent`.

```svg
<rect x="3" y="3" width="18" height="12" rx="2"/>
<path d="M12 15v2l-3.44 3.44M12 17l3.44 3.44"/>
<circle cx="7.5" cy="21.5" r="1.5"/><circle cx="16.5" cy="21.5" r="1.5"/>
```

It appears in the dashboard and orchestrator headers, the favicon, the idle screen's name chip and the boot splash.

## What roomnode changes from the design system's defaults

- **TV screens are a large display**, not one of the small panels the screens guide covers. They use the dark web
  palette (charcoal ground, caliche ink, mesquite-light accent) at viewport-relative sizes.
- **No mark on the idle screen.** The mark appears only on the boot splash, which lasts as long as the boot (about
  15 s), longer than the guide's 2 s splash.
- **Identify screen** is the light ground with charcoal ink, so it stands out across a room from the dark idle screen.
- **A picture behind the idle screen** gets a charcoal veil (a gradient) so the text stays readable.
- **The test pattern** keeps its SMPTE colour bars; only its caption uses the design system's font.
- **Body text** in the dashboard is 15 px, between the guide's body (16) and dense (14) sizes.
