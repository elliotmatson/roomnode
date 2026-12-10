---
name: dashboard-copy
description: Wording and layout rules for roomnode's device dashboard and orchestrator pages (labels, headings, help text, notices, buttons, how sources and settings are grouped, unsaved changes). Use when adding or changing any text or settings field a user sees in internal/web, internal/ui, internal/display/settings.go, an add-on's Fields/Status, or orchestrator/server, and when asked to review or tidy the dashboard's wording.
---

# roomnode dashboard copy

The dashboard is used by AV and facilities staff who know what AirPlay, NDI and
a URL are. Write like a well-made product UI (Apple TV settings, a Ubiquiti
console, the uNode), not like a tutorial. The design system (colours, type,
components) is in `docs/design.md`; this skill is about words and arrangement.

## Labels, headings and buttons

- **Use the short conventional word.** One or two words, the term the reader
  already uses: Live, Source, Services, URL, Refresh, Zoom, Transition.
  Not "On screen", "Show on screen", "Running here", "Web page address",
  "Look again", "Scan for NDI sources".
- **No time qualifiers that go stale.** Drop "right now", "currently", "at the
  moment": "Preview not available", not "Preview not available right now".
- **A button names its action and its object, nothing more.** "Open Satellite",
  not "Open Satellite's page". "Refresh", not "Look again".
- **Name a page after what it holds.** A tab of sources is "Sources"; the page
  that shows and switches what is live is "Live".
- Sentence case everywhere. Product names keep their own case (AirPlay, NDI,
  Companion, Tailscale).

## Help text and notes

- **Say only what the control can't.** If the label and the control already say
  it, there is no help text. One sentence when one is needed.
- **Don't repeat what the page shows.** No "Right now" card that restates the
  settings below it; no notice saying "look at the screen" when the preview
  already shows it; no footnote pointing at a tab that is one click away.
- **Show state instead of telling it.** After an action, change the control
  (highlight the Identify button while identifying, a Saved pill) rather than
  add a sentence.
- **One explanation, once.** A section's intro, a field's help and a notice must
  not each explain the same thing (NDI's license was explained three times).
- Plain facts, no hedging, no exclamation marks, no "please".

## Fields

- **"(required)" only where a blank is possible.** A dropdown, switch or slider
  always has a value: never mark it required.
- Units go in the label or the placeholder ("Seconds per slide"), not in help.
- Rarely changed settings go under "More settings" (`Advanced: true`).

## Arrangement

- **Settings live with the feature they belong to.** Slide pictures and their
  storage are on the Slides page; idle logos and backgrounds are on the Idle
  screen page. No separate "Media" page.
- **Group like with like.** Built-in sources (Idle, Test pattern, AirPlay, Web,
  Slides) and NDI sources are separate groups. An NDI source is shown as its
  source name with the sending computer under it, never one long wrapped
  "HOST (SOURCE)" string.
- **A list of things that have details is cards, not bullets.** NDI sources are
  cards with their computer, address and, when live, resolution and frame rate.

## Saving

Forms follow the uNode's model (`internal/ui/static/form.js`): changed fields get
a `status-warn` edge, the save bar shows "● Unsaved changes" and Revert, leaving
the page with unsaved changes asks first, and a successful save shows a Saved pill.
New forms get this by using `rn-form` and the shared `rn-fields` template.

## Doing a review

1. Read the pages as a user: `restart.sh` and the local dashboard, or the NUC.
2. List each change as `page → old → new`, grouped by page, and apply the rules
   above to every page, not only the one mentioned: the same wording usually
   appears in tests, notices, the orchestrator and `docs/`.
3. Update tests that assert the old text (`grep -rn "old text" --include=*_test.go`).
4. Check both dark and light themes and phone width before committing.
