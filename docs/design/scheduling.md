# Scheduling and Screen at a Glance

Phase 2 of the orchestrator roadmap. Phase 1 lets a room loop one
presentation (docs/design/presentations.md). Phase 2 lets the presentation
change with the time of day and week, and adds one page that shows every
room's screen.

## Schedules

A schedule says which presentation plays when, for example:

| When | Plays |
|---|---|
| Sunday 8:00–12:30 | Worship loop |
| Wednesday 18:00–20:00 | Youth night |
| 24 Dec 2026 15:00–23:00 | Christmas Eve |
| Any other time | Lobby announcements |

- An entry is either weekly (days of the week and a start and end time) or
  dated (one date, or a range of dates, with times). Dated entries win over
  weekly ones; when two entries of the same kind overlap, the one higher in
  the list wins.
- "Any other time" is the presentation that plays outside every entry. It can
  be Nothing, which leaves the room on its other sources.
- An end time before its start time runs past midnight (22:00–02:00).
- Times are the room's local time, from its own time zone setting, so one
  schedule works for rooms in different time zones.

A schedule is set where a presentation is chosen today: every room, a
profile, or one room. As with every other setting, the most specific level
that sets it wins, and it wins as a whole: a room's own schedule replaces
its profile's schedule rather than being merged with it. A plain
presentation choice is a schedule with only "any other time".

### On the wire

The `presentation` section gains a `schedule`. The orchestrator sends every
presentation the schedule names, so the room downloads them all ahead of
time and changes between them without the orchestrator:

```json
"presentation": {
  "playing": "lobby",
  "schedule": [
    {"days": ["sun"], "start": "08:00", "end": "12:30", "playing": "worship"},
    {"from": "2026-12-24", "to": "2026-12-24", "start": "15:00", "end": "23:00", "playing": "xmas"}
  ],
  "presentations": [{"id": "lobby", "…": "…"}, {"id": "worship"}, {"id": "xmas"}]
}
```

`playing` stays the fallback, so a device that predates schedules keeps
playing it. `"playing": ""` in an entry means Nothing for that time.

### On the device

`internal/presentation` works out the current presentation from the
schedule and the local clock, and checks again at each entry's start and end
(and when the clock or time zone changes). The display's Presentation source
follows it, and the schedule switches to that source only from Idle (a
source picked by hand holds, docs/design/remote.md); switching between presentations uses the same path as changing
slides. The dashboard's Presentation page shows what's playing now and what
plays next, and when.

Rooms keep following their schedule with the orchestrator or the internet
down. The clock comes from NTP; a room that has never synced its clock plays
"any other time".

### In the orchestrator

The Presentation card on the every-room, profile and room pages becomes a
schedule editor: the "any other time" choice as today, plus a list of
entries (days or dates, start, end, presentation) with Add, Up/Down and
Remove. Presentations used by any schedule list where they're used.

## Screen at a Glance

A page with a tile for every room, in the Rooms page's order and filter:

- the room's latest screen preview, its name and status dot;
- what it's showing (source, and the presentation and slide when it's
  playing one), and what plays next by schedule;
- a link to the room's page.

Rooms send previews only while someone has their page open (the "watch" the
room page sets). The glance page watches every room it shows at a slower
rate (one preview every 15 s, against 4 s on a room's page) and stops when
the page is closed, so a fleet that nobody is looking at sends nothing.
Tiles refresh in place without reloading the page.

## Status

Built:

- Schedules on rooms (`internal/presentation/schedule.go`). Rooms work out
  what plays from their own clock and time zone. They wake at each change,
  and every 30 s to notice a clock or time zone change. The room's dashboard
  shows what plays now and next.
- The schedule editor on the every-room, profile and room settings pages,
  and sending schedules to rooms (`orchestrator/server/presentations.go`).
  A level that sets a presentation always sends a schedule, even an empty
  one, so the most specific level wins as a whole. Up and Down reorder
  lines.
- The Screens page (`/ui/screens`). Rooms report their presentation's now
  and next in their heartbeat (`fleetapi.PresentationStatus`).

- Clock trust (`internal/clock`). A room follows its schedule once its
  clock is synced, and keeps following it offline after that: the first
  sync is remembered in the state directory, and the hardware clock keeps
  time across reboots. A room whose clock has never been synced plays
  "any other time" and says why on its dashboard.

Not built: the slide number on Screens tiles (the picture shows the slide).

## Not in phase 2

Per-slide schedules, a calendar view, schedules from Planning Center (phase
4), the phone remote (phase 3).
