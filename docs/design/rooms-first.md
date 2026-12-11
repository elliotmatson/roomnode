# Rooms first, orchestrator optional

A roomnode must do its whole job on its own. A small church with two
screens runs them from each room's dashboard and never installs an
orchestrator. The orchestrator is an add-on for organizations with many
rooms: it writes the same settings to many rooms at once and gathers their
status in one place. It never becomes something a room needs in order to
play.

Both are self-hosted. Nothing may assume the internet: a room may be on a
network with no way out, and an orchestrator may be reachable only on the
local network or over Tailscale. A public address, Cloudflare, or any
cloud service is something an organization can add, never something a
feature depends on. A feature that needs the internet by its nature (an
HLS stream from a streaming service) says so where it's chosen and fails
plainly without it.

## The rule

- **The room owns playback and everything a person in the room touches.**
  Players, presentations, schedules, storage, the phone remote and its
  pairing all live on the room, with the room's dashboard as their editor.
- **The orchestrator owns what spans rooms.** Shared libraries, settings
  for many rooms, a fleet view, accounts, remote links and relaying
  commands to rooms the phone can't reach directly.
- **The orchestrator writes into the room's own structures; it doesn't
  replace them.** It sends presentations, schedules and settings in the same
  formats the room's dashboard edits. A room cut off from the orchestrator
  keeps doing what it was told, and its dashboard keeps working.
- **One format, two editors.** A presentation, a schedule or a bundle file
  means the same thing on both sides. Features are built in the room first,
  then the orchestrator learns to set them for many rooms.
- **Downloaded ahead.** Anything the orchestrator might ask a room to play,
  including what a phone may pick, is sent and downloaded before it's
  needed, so playing it never waits on the orchestrator or the internet.

## Where each feature lives

| Feature | In the room | In the orchestrator |
|---|---|---|
| Presentations, slides, transitions | Plays them; makes and edits its own | Makes and edits shared ones, sends them to rooms |
| Manual advance (stays on a slide until Next) | A presentation setting (`advance: "manual"`); player and Next/Previous (built) | Same setting in its editor, with seconds per picture and transition (built) |
| Placeholder slides (planned, no content yet) | Player skips them; editor makes and fills them (built) | Same: add, then **Fill** with a file from Content (built) |
| HLS live stream slides | Plays them muted in the presentation page (the browser's own HLS); reports streams it can't play (built) | Same slide type in its editor (built) |
| Schedule (weekly and dated entries) | Runs it; **its own schedule for its own presentations** (new) | Schedules for every room, a profile or one room |
| Calendar view of a schedule | Week view of the room's schedule | Week view across rooms and profiles |
| Storage: download ahead, eviction order, reserve | All of it: most-needed first, **Keep free** (built) | Shows each room's storage and problems (built) |
| Problems (a download failed, no space, storage low, nothing can play) | Works them out, shows them, reports them in the heartbeat (built) | Counts them on Rooms, lists them on the room's page (built) |
| Bundle export and import (zip) | Export and import on its dashboard | Same format, both ways |
| Presentation preview | A preview page behind the dashboard login | A shareable preview link for people without an account |
| Library folders and tags | No: a room has few presentations | Folders, tags, colours |
| Calendars as named things rooms follow | No: a room has one schedule | Profiles, shown as calendars ("Kids calendar") |
| Location (campus, building) | No | A field on each room, for grouping |
| Joining | Its dashboard takes the orchestrator's address and a joining code (as today) | Makes joining codes |
| Phone remote page and API | Serves them; pairing by QR code on the TV | Serves the same page for remote links, relays commands |
| Phone remote setting | On/off, enforced here | Can turn it on for many rooms |
| Remote links, for one room or a group, at whatever address the orchestrator is reached (LAN, Tailscale, or a public name if the org adds one) | No | Yes (built) |
| What a phone may play | Everything the room has | Also sends the presentations tagged for the room, so they're on hand (built) |

## What this changes

- The room gets its own schedule (built): the same weekly and dated
  entries and the same form code (internal/presentation/form.go) as the
  orchestrator's, for its own presentations, with a week view. It plays
  whenever the orchestrator chooses nothing; its Default became its "any
  other time".
- The phone remote is built on the room first (pairing codes on a
  network that reaches the room), then the orchestrator's remote links
  reuse the same page and API (both built). This swaps steps 3 and 4 in
  docs/design/remote.md.
