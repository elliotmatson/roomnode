# Phone remote

Phase 3 of the orchestrator roadmap. Phases 1 and 2 let rooms play
presentations on a schedule (docs/design/presentations.md,
docs/design/scheduling.md). Phase 3 lets someone in a room take over its
screen from their phone for a while (show the welcome slides now, hold on
this slide, switch to the laptop) without an orchestrator account, and hand
it back to the schedule afterwards.

Status: agreed. Steps 1 and 2 (overrides on the room, and the
orchestrator's controls) are built; the rest is being built in the order at
the end.

## Who

Volunteers and staff running an event: a host, a teacher, a tech
volunteer. They aren't orchestrator admins. An admin gives them access to
one room, for a limited time.

## Two ways in

1. **Remote link** (main way): an admin makes a link for a room in the
   orchestrator and sends it (text, email, chat). Whoever opens it controls
   that room until the link runs out. It works from any network, because it
   goes through the orchestrator's public remote address (below). Nothing
   is shown on the TV, so nobody in the room can scan their way in.
2. **Pairing code** (for rooms without internet): staff press **Pair a
   phone** on the room's own dashboard; the TV shows a QR code and a
   six-digit code for 2 minutes. This only works on a network that can
   reach the room, and keeps working with the orchestrator or internet
   down.

Both open the same phone page and use the same small remote API (below),
served by the orchestrator for links and by the room for pairing codes.

Decisions:

- Access lasts until the end of the day in the room's time zone, unless the
  admin picks a shorter time (1 hour, 4 hours) for a link.
- Only staff start it: the orchestrator for links, the room's password
  protected dashboard for pairing codes. Nothing on the idle screen invites
  pairing.
- The remote offers all of the room's sources.
- Remote is **off** in every room until an admin turns it on (a setting, so
  every room, a profile or one room can turn it on). Off means no links can
  be made for the room and the room refuses pairing and remote commands.

## What the remote can do

One phone-sized page:

- **Now playing**: the source, the presentation and slide, and the screen
  picture.
- **Presentation**: Previous, Pause/Resume, Next.
- **Play**: the presentations this room has (the ones its schedule names)
  and **Nothing**, for 30 minutes, 1 hour, until the schedule's next
  change, or until stopped.
- **Sources**: the room's other sources (Phones and Macs, Web page, NDI
  sources), each one tap.
- **Back to schedule**: drop every override.

Not on the remote: settings, restart and reboot, software updates,
identify, anything else the dashboard password protects.

## Overrides

Today, when the schedule moves to a new presentation, the room switches to
the Presentation source whatever is on screen, including a source someone
picked by hand (cmd/roomnoded/main.go, OnChange): the schedule can take the
screen away from someone's laptop. Phase 3 makes the choice explicit:

- A source picked by hand (remote, dashboard or orchestrator), other than
  Presentation, **holds** until someone presses **Back to schedule** or
  picks Presentation. The schedule keeps moving underneath, so Back to
  schedule shows what it plays now.
- A presentation picked on the remote (or the orchestrator) plays for the
  chosen time, then the schedule takes over again.

An override is stored with what it is and until when:

```json
{"playing": "welcome", "until": "2026-12-13T10:00:00-06:00", "by": "link: Sam"}
{"source": "Phones and Macs", "by": "dashboard"}
```

- No `until` means until someone changes it or presses Back to schedule.
  "Until the schedule's next change" is stored as that time.
- The override is kept in the state directory and survives a restart. A
  settings push doesn't clear it; deleting the presentation it plays does.

Previous, Pause and Next take the room off the shared loop timing (rooms
playing the same presentation show the same slide at the same moment). The
room keeps its own position until Back to schedule or a change of
presentation, then rejoins the shared timing. Pause holds the slide on
screen, a video included.

## The remote API

The phone page is static HTML and JavaScript. It talks to:

- `GET  …/state`: source, sources, presentation, slide, paused, override
  and until, the presentations it may play, and when access ends.
- `POST …/do` with `{"action": "next" | "previous" | "pause" | "resume" |
  "play" | "source" | "schedule", …}`.
- `GET  …/preview`: the screen picture.

On the room (pairing codes) this is `/remote/api/…`, answered directly. On
the orchestrator (links) it is `/r/api/…`: the orchestrator checks the link,
sends the action to the room as a `presentation` command over the command
channel (rooms hold it open, so it arrives within a second) and answers
from the room's latest heartbeat and preview. While a remote page is open
the room counts as watched, so its picture refreshes every 4 s.

## Public remote address and Cloudflare Zero Trust

The orchestrator's admin pages will go behind a Cloudflare Access login.
Remote links must not, since the people using them have no account. So
the orchestrator answers on two names:

| Name | Example | In front | Serves |
|---|---|---|---|
| Admin | `roomnode.example.org` (today the Tailscale name) | Cloudflare Access application | everything but `/r/` |
| Remote | `remote.example.org` | Cloudflare Tunnel, no Access app (or an Access *Bypass* policy) | only `/r/` and its static files |

- `ROOMNODE_REMOTE_URL` sets the remote name; links use it. Unset, links use
  the admin address (fine on Tailscale, for testing).
- The orchestrator routes by host: on the remote name every path except
  `/r/…` is 404, so a mistake in the Access setup can't expose the admin
  pages, and `/r/` on the admin name is 404 too once a remote name is set.
- Both names reach the same orchestrator through one `cloudflared` tunnel
  with two public hostnames. No port is opened; rooms keep talking to the
  orchestrator as they do now (they're unaffected by Access as long as
  their API paths are given a Bypass policy or reached over Tailscale; the
  setup guide will say which).
- Later (phase 4), the orchestrator can accept the Cloudflare Access login
  itself (the `Cf-Access-Jwt-Assertion` header, checked against the team's
  keys) instead of its own password, with the e-mail as the user, like the
  existing OIDC sign-in.

### Links

- A link is `https://remote.example.org/r/<token>`, the token 128 random
  bits, stored hashed with the room, an optional name ("Sam", "Youth
  night"), who made it and when it ends.
- Opening it sets a cookie for `/r/` and redirects to `/r/`, so the token
  leaves the address bar and history and isn't sent as a Referer. The link
  itself keeps working until it ends, so the same person can open it on a
  second device. Anyone holding the link can use it: send it only to the
  person running the event.
- The room's page in the orchestrator lists its links with who they're
  for and when they end, each with **Revoke**; **Revoke all** ends them
  all. Making a link is **Send a remote link**: name, how long, then Copy
  and, on phones, Share.
- Remote API calls are rate-limited per link; every action is logged with
  the link's name and shown in the room's command history ("Next, from
  Sam's link").

## In the orchestrator

- Rooms report an active override in their heartbeat
  (`fleetapi.PresentationStatus` gains `override`, `by` and `until`). Screens
  tiles and the room's page show it: "Welcome, from Sam's link, until 10:00".
- A room's page gets the remote's controls through the `presentation`
  command, the link list, and Back to schedule.

## Order of work

1. Overrides on the room: Previous/Pause/Next, play for a time, hand-picked
   sources holding, Back to schedule; shown on the room's dashboard.
2. The `presentation` command, the orchestrator's controls on a room's page,
   and overrides in heartbeats and on Screens.
3. Remote links: the phone page, `/r/` on the orchestrator, link list,
   host routing and `ROOMNODE_REMOTE_URL`, the Remote setting, and a setup
   guide for the Cloudflare side.
4. Pairing codes on the room for rooms without internet, reusing the phone
   page.

## Not in phase 3

User accounts and roles in the orchestrator, and Cloudflare Access as its
sign-in (phase 4); Planning Center imports (phase 4); volume and TV input
switching (needs CEC; separate); a native app.
