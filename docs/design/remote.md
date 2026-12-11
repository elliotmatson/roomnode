# Phone remote

Phase 3 of the orchestrator roadmap. Phases 1 and 2 let rooms play
presentations on a schedule (docs/design/presentations.md,
docs/design/scheduling.md). Phase 3 lets someone in a room take over its
screen from their phone for a while (show the welcome slides now, hold on
this slide, switch to the laptop) without an orchestrator account, and hand
it back to the schedule afterwards.

Status: agreed, revised after looking at Renewed Vision's ProDisplay.
Steps 1 to 4 (overrides on the room, the orchestrator's controls, the
phone remote on the room, and remote links) are built, except sending
rooms the presentations tagged for them, which is next. The remote follows
docs/design/rooms-first.md: it works with the room alone, and the
orchestrator adds links that work from anywhere and links for a group of
rooms.

## Who

Volunteers and staff running an event: a host, a teacher, a tech
volunteer. They aren't orchestrator admins. An admin gives them access to
one room, for a limited time.

## Two ways in

1. **Pairing code** (every room, no orchestrator needed): staff press
   **Pair a phone** on the room's own dashboard; the TV shows a QR code and
   a six-digit code for 2 minutes. The phone must be on a network that can
   reach the room. It keeps working with the orchestrator or internet down.
2. **Remote link** (with an orchestrator): an admin makes a link in the
   orchestrator and sends it (text, email, chat). Whoever opens it controls
   the link's rooms until it runs out. It works on any network that can
   reach the orchestrator: the local network, Tailscale, or, if the
   organization adds one, a public remote address (below). The phone no
   longer has to reach the room itself.
   Nothing is shown on the TV, so nobody in the room can scan their way in.
   A link is for one room or for a group: every room with a tag or in a
   profile ("every kids room"), so one person can run a whole wing.

Both open the same phone page and use the same small remote API (below),
served by the room for pairing codes and by the orchestrator for links.
The page is one set of files, built into both.

Decisions:

- Access lasts until the end of the day in the room's time zone, unless the
  admin picks a shorter time (1 hour, 4 hours) for a link.
- Only staff start it: the room's password protected dashboard for pairing
  codes, the orchestrator for links. Nothing on the idle screen invites
  pairing.
- The remote offers all of the room's sources.
- Remote is **off** in every room until it's turned on: the **Phone
  remote** setting on the room's dashboard, which the orchestrator can also
  set for every room, a profile or one room. Off means the room refuses
  pairing and commands from phones, and no links can be made for it. The
  room enforces it, so it holds whatever the orchestrator does.

## What the remote can do

One phone-sized page:

- **Rooms** (group links only): pick the room; each shows what it plays.
- **Now playing**: the source, the presentation, the slide on screen and
  the **next slide**, and the screen picture.
- **Presentation**: Previous, Pause/Resume, Next. For a presentation set to
  advance by hand, Next and Previous are the main controls.
- **Play**: every presentation the room has (its own, and those the
  orchestrator sent it, including ones tagged for the room so they're
  downloaded ahead) and **Nothing**, for 30 minutes, 1 hour, until the
  schedule's next change, or until stopped. Long lists can be filtered by
  tag.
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

- `GET  …/state`: source, sources, presentation, slide and next slide (with
  thumbnails), paused, override and until, the presentations it may play,
  and when access ends. On the orchestrator, for a group link, a list of
  rooms; the other calls then name the room.
- `POST …/do` with `{"action": "next" | "previous" | "pause" | "resume" |
  "play" | "source" | "schedule", …}`.
- `GET  …/preview`: the screen picture.

On the room (pairing codes) this is `/remote/api/…`, answered directly. On
the orchestrator (links) it is `/r/api/…`: the orchestrator checks the link,
sends the action to the room as a `presentation` command over the command
channel (rooms hold it open, so it arrives within a second) and answers
from the room's latest heartbeat and preview. The room reports what the
phone needs (the slide on screen and the next one, the presentations it
has) in its heartbeat, so both servers give the same answer; while a phone
or admin is watching, the room sends it every 5 seconds, and right after a
remote command. Slide thumbnails show on the room's page only. While a remote page is open
the room counts as watched, so its picture refreshes every 4 s.

## Addresses

By default links use the address admins use (`ROOMNODE_PUBLIC_URL`, or the
address the link was made from), so a link made on the local network or
over Tailscale works for phones on that network. Nothing else is needed,
and nothing assumes the internet.

### Optional: a public remote address (for example Cloudflare)

An organization that wants links to work from phones on any network can
give the orchestrator a second, public name for the remote only. If its
admin pages also go behind a login such as Cloudflare Access, remote links
must not, since the people using them have no account. So the
orchestrator answers on two names:

| Name | Example | In front | Serves |
|---|---|---|---|
| Admin | `roomnode.example.org` (today the Tailscale name) | Cloudflare Access application | everything but `/r/` |
| Remote | `remote.example.org` | Cloudflare Tunnel, no Access app (or an Access *Bypass* policy) | only `/r/` and its static files |

- `ROOMNODE_REMOTE_URL` sets the remote name; links use it. Unset (the
  default), links use the admin address and nothing below applies.
- The orchestrator routes by host: on the remote name every path except
  `/r/…` is 404, so a mistake in the Access setup can't expose the admin
  pages, and `/r/` on the admin name is 404 too once a remote name is set.
- Both names reach the same orchestrator through one `cloudflared` tunnel
  with two public hostnames. No port is opened; rooms keep talking to the
  orchestrator as they do now (they're unaffected by Access as long as
  their API paths are given a Bypass policy or reached over Tailscale; the
  setup guide will say which).
- The setup guide covers Cloudflare as one example; any reverse proxy or
  tunnel that sends the remote name to the orchestrator works.
- Later (phase 4), the orchestrator can accept the Cloudflare Access login
  itself (the `Cf-Access-Jwt-Assertion` header, checked against the team's
  keys) instead of its own password, with the e-mail as the user, like the
  existing OIDC sign-in.

### Links

- A link is `<address>/r/<token>`, the token 128 random
  bits, stored hashed with its rooms (one room, a tag or a profile, worked
  out when it's used so a room added to the tag is included), an optional
  name ("Sam", "Youth night"), who made it and when it ends.
- Opening it sets a cookie for `/r/` and redirects to `/r/`, so the token
  leaves the address bar and history and isn't sent as a Referer. The link
  itself keeps working until it ends, so the same person can open it on a
  second device. Anyone holding the link can use it: send it only to the
  person running the event.
- The room's page in the orchestrator lists the links that reach it with
  who they're for and when they end, each with **Revoke**; **Revoke all**
  ends them all. Making a link is **Send a remote link**: name, which rooms
  (this room, or a tag or profile it's in), how long, then Copy and, on
  phones, Share. A **Remote links** page lists every link.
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
   sources holding, Back to schedule; shown on the room's dashboard. Built.
2. The `presentation` command, the orchestrator's controls on a room's page,
   and overrides in heartbeats and on Screens. Built.
3. The phone remote on the room: the Phone remote setting, the phone page
   and `/remote/api/` served by the room, the next slide, Play listing
   everything the room has, and **Pair a phone** (QR code and six-digit
   code on the TV, a cookie for the phone until the end of the day).
4. Remote links on the orchestrator: the same page at `/r/`, links for one
   room or a group, link lists and Revoke, host routing and
   the optional `ROOMNODE_REMOTE_URL`, and a guide for adding a public
   remote address (Cloudflare as the example). Built. Still to do:
   presentations tagged for a room sent to it, so Play lists them.

Alongside, in the room first (docs/design/rooms-first.md): manual advance
presentations, placeholder slides and the room's own schedule, all built.

## Not in phase 3

User accounts and roles in the orchestrator, and Cloudflare Access as its
sign-in (phase 4); Planning Center imports (phase 4); volume and TV input
switching (needs CEC; separate); a native app.
