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
| Idle-screen background patterns | `internal/ui/static/patterns/` (SVGs; also the dashboard's thumbnails) |
| Wording rules for the dashboard | `.claude/skills/dashboard-copy/SKILL.md` |

## The mark

roomnode's mark is a screen on a stand, drawn like the design system's icons (24-unit grid, one 2-unit round
stroke), in `ink` (caliche on dark):

```svg
<rect x="3" y="4" width="18" height="12" rx="2"/>
<path d="M8 20h8M12 16v4"/>
```

It appears in the dashboard and orchestrator headers, the favicon, the idle screen's name chip and the boot splash.

## What roomnode changes from the design system's defaults

- **TV screens are a large display**, not one of the small panels the screens guide covers. They use the dark web
  palette (charcoal ground, caliche ink, mesquite-light accent) at viewport-relative sizes.
- **No mark on the idle screen.** The mark appears only on the boot splash, which lasts as long as the boot (about
  15 s), longer than the guide's 2 s splash.
- **Identify screen** is the light ground with charcoal ink, so it stands out across a room from the dark idle screen.
- **A picture behind the idle screen** gets a charcoal veil (a gradient) so the text stays readable.
- **Idle-screen background presets** are the dark tints of the palette (Mesquite, Slate, Clay, Ochre, Stone) and
  patterns. The trace patterns are the brand kit's trace pattern (`11_Patterns`): its dark and PCB colourways, and
  the dark one recoloured onto the Mesquite and Slate tints. The light colourway is left out: the idle screen's text
  is light.
- **The test pattern** keeps its SMPTE colour bars; only its caption uses the design system's font.
- **Body text** in the dashboard is 15 px, between the guide's body (16) and dense (14) sizes.

## Dashboard patterns

- **Saving** follows the uNode: a settings form saves on **Save**; each changed field gets a `status-warn` edge, the
  save bar shows "● Unsaved changes" and **Revert**, and leaving the page asks first (`internal/ui/static/form.js`,
  for every form with fields and a submit button).
- **Picture choices** (the idle screen's logo and background) are a grid of thumbnails with an **Upload** tile, the
  `picture` field type in `internal/ui/form.go`. Colour swatches are set from `data-swatch` by script, because the
  CSP forbids inline styles. Uploaded pictures get a delete button on their thumbnail.
- **Sideways-scrolling rows** (the tabs and the status bar on a phone) hide their scrollbar; the edge with more past
  it fades, and the current tab is scrolled into view (`internal/web/static/app.js`).
- **Screen sizes**: check pages at 320, 375, 768 and 1280 px wide. Nothing but a table or a tab row may scroll
  sideways; long words (paths, commands in an error) wrap.
