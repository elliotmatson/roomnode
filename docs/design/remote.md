# Phone remote and pairing codes

Phase 3 of the orchestrator roadmap. Phases 1 and 2 let rooms play
presentations on a schedule (docs/design/presentations.md,
docs/design/scheduling.md). Phase 3 lets someone standing in a room take
over its screen from their phone for a while (show the welcome slides now,
hold on this slide, switch to the laptop) without an orchestrator account,
and hand it back to the schedule afterwards.

Status: proposed, not built. Open questions are at the end.

## Who and where

The people using it are volunteers and staff in the room: a host, a
teacher, a tech volunteer. They aren't orchestrator admins, they have a
phone, and they're on the building's Wi-Fi.

The remote is served by the room itself, not the orchestrator:

- The orchestrator is reached over Tailscale; most phones in the building
  aren't on the tailnet, but they are on the same network as the room.
- It keeps working when the orchestrator or the internet is down, like the
  schedule does.
- Pairing is about being in the room, and only the room knows that.

Admins who are signed in to the orchestrator get the same controls on a
room's page and on Screens tiles (see "In the orchestrator").

## Pairing

1. Someone asks the room for a code: the **Pair a phone** button on the
   room's dashboard, a remote already paired, or the orchestrator.
2. The TV shows, in a corner over whatever is playing, a QR code and a
   six-digit code for 2 minutes. The QR code opens
   `http://<room address>/remote?code=123456`; typing the room's address
   and the code works too.
3. The phone is paired: it gets a cookie for that room, good for 12 hours
   (one event). The TV says "Phone paired".

Rules:

- A code works once and only while it's on screen. Wrong codes are
  throttled like dashboard passwords.
- "Unpair all phones" on the dashboard and in the orchestrator ends every
  pairing at once. Pairings are kept, hashed, in the state directory, so a
  restart doesn't unpair anyone.
- A **Remote** setting per room: Off (default), On. When it's off, the
  remote page and pairing don't exist.

The dashboard is plain HTTP on the local network, so someone on that
network could copy a pairing cookie. Short lifetimes and "Unpair all" limit
the damage; a paired phone can only do what's listed below.

## What a paired phone can do

One phone-sized page:

- **Now playing**: the source, the presentation and slide, and the screen
  picture (the same preview the dashboard has).
- **Presentation**: Previous, Pause/Resume, Next.
- **Play**: a list of presentations this room has (the ones its schedule
  names) and **Nothing**, with how long: 30 minutes, 1 hour, until the
  schedule's next change, or until stopped.
- **Sources**: the room's other sources (Phones and Macs, Web page, NDI
  sources), each one tap.
- **Back to schedule**: drop every override.

Not on the remote: settings, restart and reboot, software updates,
anything the dashboard password protects.

## Overrides

Today, when the schedule moves to a new presentation, the room switches
to the Presentation source whatever is on screen, including a source
someone picked by hand (cmd/roomnoded/main.go, OnChange). That's right for
an idle room and wrong for a room where someone is presenting from a
laptop. Phase 3 makes the choice explicit: a source picked by hand, on the
remote, the dashboard or the orchestrator, is an override, and the
schedule doesn't take the screen from it until it ends.

An override is what the remote (or the orchestrator) chose, and until when:

```json
{"kind": "presentation", "id": "welcome", "until": "2026-12-13T10:00:00-06:00", "by": "phone"}
{"kind": "source", "name": "Phones and Macs", "until": "", "by": "orchestrator"}
```

- `until` empty means until someone changes it or presses **Back to
  schedule**. "Until the schedule's next change" is stored as that time.
- When an override ends, the room goes back to what its schedule plays now.
- The override is kept in the state directory, so it survives a restart.
- A newer settings push from the orchestrator doesn't clear it; deleting
  the presentation it plays does.

Previous, Pause and Next take the room off the shared loop timing (rooms
playing the same presentation show the same slide at the same moment).
The room keeps its own position until **Back to schedule** or the next
schedule change, then rejoins the shared timing.

## In the orchestrator

- Rooms report an active override in their heartbeat
  (`fleetapi.PresentationStatus` gains `override` and `until`). Screens tiles
  and the room's page show it: "Welcome, from a phone, until 10:00".
- A room's page gets the remote's controls (Previous, Pause, Next, Play …
  for …, Back to schedule) through a new `presentation` command, and
  **Pair a phone** / **Unpair all phones** buttons.
- The Rooms list and Screens get a filter for rooms with an override.

## Order of work

1. Overrides and Previous/Pause/Next in `internal/presentation` and the
   display, with tests. Shown on the room's dashboard with Back to schedule.
2. The `presentation` command and the orchestrator's controls; overrides in
   the heartbeat, on Screens and on the room's page.
3. Pairing (codes on the TV, cookies, Unpair all, the Remote setting) and
   the phone page.
4. Check it on the NUC with a phone on the same Wi-Fi.

Steps 1–2 are useful without pairing (admins can take over a room from the
orchestrator), so they can ship first.

## Open questions

1. **Network:** are phones on the same network as the rooms, or on a guest
   Wi-Fi that can't reach them? If guests are isolated, the remote has to
   go through the orchestrator, which then needs a public address.
2. **Who can ask for a code:** only the dashboard and the orchestrator (an
   admin starts it), or also a small "Pair" hint on the idle screen so anyone
   in the room can?
3. **Pairing length:** 12 hours, or until the end of the day in the room's
   time zone?
4. **Sources on the remote:** every source, or a list chosen per room
   (for example no web page)?
5. **A source picked by hand:** should it hold until someone hands the room
   back (proposed), or until the schedule's next change? Today the
   schedule's next change takes the screen back.
6. **Default:** Remote off in every room until an admin turns it on (as
   proposed), or on for rooms in a profile?

## Not in phase 3

User accounts and roles in the orchestrator (phase 4), Planning Center
imports (phase 4), volume and input switching on the TV itself (needs
CEC; separate), a native app.
