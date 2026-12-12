# Managing many rooms: the orchestrator

The **orchestrator** is one web dashboard for all your roomnode devices. From
it you can see every room, change settings for many rooms at once, switch
what a screen shows, and update their software.

Devices reach the orchestrator over [Tailscale](first-setup.md#7-remote-access-with-tailscale-optional),
so they can be on any network.

## Add a device

1. In the orchestrator, open **Tokens** and create an enrollment token. This
   is a one-time join code. Pick the tags the room gets, and how long
   the token stays valid.
   <!-- TODO: confirm after merge (page and button names) -->
2. On the device's dashboard, turn on Tailscale and log in (see
   [First setup](first-setup.md)).
3. On the device's **Orchestrator** page, enter:
   - **Orchestrator URL**: your orchestrator's Tailscale address, e.g.
     `https://roomnode.<your-tailnet>.ts.net`;
   - **Enrollment token**: the code from step 1.
4. Save. Within a minute the device appears in the orchestrator's device
   list.

After it joins, the device forgets the token. It keeps its own key to the
orchestrator.

## Tags

A tag is a label on a room, such as "Sanctuary", "Classrooms" or "North
campus". A room can have several. Put tags on a room from its page, or give
them to a joining code so new rooms get them. The **Tags** page lists every
tag with its rooms and the profiles that use it.

## Settings for many rooms

Settings can be set at three levels:

1. **Every room**: applies to all rooms.
2. **Profiles**: a profile is a named set of settings for the rooms with any
   of its tags, and for rooms you choose one by one. It wins over *every
   room*. When two profiles set the same thing for a room, the one higher in
   the **Profiles** list wins; use Up and Down to change the order.
3. **One room**: set on the device itself, or on its fleet settings page in
   the orchestrator. Wins over both.

On the *every room*, profile and room pages, each setting has a "Set for"
tick box. Unticked means "leave it to the other levels"; ticked means "set it
here". Only what's ticked is sent; everything else on each room stays as it
was. A room's page lists the profiles it gets.

**Sound output** and **Volume** (under Display, Output) can be set this way
too. Sound outputs are named after the hardware, so a profile's choice suits
rooms with the same kind of device; a room without that output plays through
its own and shows the problem (below).

## Presentations

A presentation is a loop of slides that rooms play on their own: pictures
and videos from **Content**, web pages, and NDI sources.

1. Upload pictures and videos in **Content**. Videos must be MP4 (H.264) or
   WebM.
2. In **Presentations**, make a presentation and add slides. Each slide
   shows for its seconds; left blank, a picture, web page, stream or NDI
   source shows for 10 seconds and a video for its own length. **Add a
   stream** shows a live HLS stream (an address ending in `.m3u8`, from
   your encoder or streaming service), muted unless you set its **Sound**
   to **Sound on**. A stream that won't play
   shows black, is listed under the room's problems, and is tried again
   every 10 seconds.
   **Add a placeholder** holds a place for a slide not made yet, with a
   note; rooms skip it until **Fill** puts a picture or video in its
   place. Under **Presentation**, set its seconds per picture, transition
   (Fade or Cut), scaling (**Fit**: the whole picture with bars if needed;
   **Fill**: cropped to cover the screen; **Stretch**: distorted to cover
   it) and advance: **Manual** stays on each slide until someone presses
   Next. A picture or video's own scaling, next to its seconds, overrides
   the presentation's.
3. Choose it under **Presentation** on the *every room*, profile or room
   settings page. These choices win in the same order as other settings.
   Choose **Nothing** to stop a room playing.

Rooms download the files, switch to the **Presentation** source, and keep
playing if the orchestrator goes offline. Rooms playing the same
presentation stay on the same slide. To show something else, pick another
source; pick **Presentation** again to go back.

To have a presentation on hand without scheduling it, tick tags under
**Tags** on its page. Rooms with one of those tags download it, and their
phone remote, dashboard and page here can play it for a while.

Rooms download what plays now first, then what plays next. If a room runs
short of space, **Rooms** shows a problem count next to it, and its page
lists the problems (a download that failed, not enough space) with its
storage. Lower **Keep free** on the room's Presentations page or make space, and the room tries
again on its own.

### Schedules

Under **Schedule** on the same card, add lines that play another
presentation, or nothing, at set times:

- **Weekly** lines play on the days you tick, between two times.
- **Dates** lines play between two times on each day from one date to
  another, for holidays and events.

What's chosen above the schedule, **Any other time**, plays outside every
line. Dated lines win over weekly ones, and higher lines over lower ones;
**Up** and **Down** move a line.
An end time before the start runs past midnight; 00:00 to 00:00 is the
whole day. Times are in each room's own **Time zone** (one of its
settings), and rooms follow their schedule with the orchestrator offline.
A new room needs the internet once to set its clock before it follows a
schedule; until then it plays **Any other time**.

The schedule only takes the screen from **Idle**. A source someone picked
by hand, such as a laptop on Phones and Macs, stays on screen until someone
picks **Presentation** again or presses **Back to schedule**.

On the room's own dashboard, the **Presentation** card has **Previous**,
**Pause** and **Next** while a presentation plays, and **Back to
schedule** when the room has moved away from it. Previous and Next move
only that room; Back to schedule puts it back in step with other rooms
playing the same presentation.

## Screens

**Screens** shows what every room is showing: a picture of each screen,
its source and presentation, and what its schedule plays next. Pictures
refresh every 15 seconds while the page is open. Choose a room to open
its page.

## Control a room

On a device's page in the orchestrator:

- **Sources**: switch what the screen shows.
- **Presentation**: **Previous**, **Pause** and **Next**; **Play** a
  presentation the room has, including those made on its own dashboard (or
  nothing), for 30 minutes, an hour, until the
  schedule changes, or until changed; and **Back to schedule**. What a room
  plays instead of its schedule, and who chose it, also shows on its
  **Screens** tile.
- **Identify**: shows the device's name and address in large text on its TV
  for a few seconds, so you can tell which screen is which.
- **Restart** restarts roomnode on the device; **Reboot** restarts the whole
  device. Both ask before they go ahead.
- The preview shows what's on the screen. If no TV is connected, it says
  **No screen connected**.
- **Sound**: the output sound goes to, the volume, and the loudest moment in
  the last 30 seconds (or **silent**). If the chosen output isn't there, the
  line says so and the room gets a red **Sound** mark in the room list.
<!-- TODO: confirm after merge (Identify and preview wording) -->

## Remote links

A remote link lets someone without an orchestrator account, such as
whoever runs an event, control rooms from their phone: Previous, Pause and
Next, play a presentation for a while, switch sources and Back to schedule.
Turn on **Phone remote** for the rooms first (on a room's page, in a
profile, or for every room).

On a room's page, under **Phone remote**, fill in who it's for, which
rooms (this room, or every room with one of its tags or in one of its
profiles) and when it ends (end of today in the room's time zone, or in 1
or 4 hours), then **Send a remote link**. Copy the link (or **Share** it on
a phone): it's shown once. Anyone holding it can use it until it ends, so
send it only to the person running the event. A link to a tag or profile
includes rooms given that tag later.

The room's page lists the links that reach it; **Revoke** ends one, and
**Revoke all** ends them all. **Remote links** in the sidebar lists every
link. The room's history shows each action as from that link ("Sam's
link").

Links use the address you open the orchestrator at (or
`ROOMNODE_PUBLIC_URL`), so phones must be able to reach it: on the same
network or on Tailscale.

### A public address for links (optional)

To let links work from phones on any network, give the orchestrator a
second name for the remote only and set `ROOMNODE_REMOTE_URL` to it, for
example `https://remote.example.org`. Links then use that name. On it,
everything except `/r/` is refused, and `/r/` is refused on every other
name, so the admin pages can't be reached through it.

With Cloudflare, for example: add a public hostname for the remote name to
the `cloudflared` tunnel that already reaches the orchestrator (or a new
one), pointing at the orchestrator's address. If the admin name is behind
Cloudflare Access, don't put the remote name behind it (or give it a
Bypass policy): people using links have no account. Any reverse proxy or
tunnel that sends the remote name to the orchestrator works the same way.

## Software updates

Each device can update itself: open **Device › Updates** on its dashboard.
The **Software** card shows the installed version and the newest
release, with an **Update to …** button. Under **All versions** you can
install any release, including going back to an older one. **Settings**
choose between stable releases and betas (test versions), and
whether updates install automatically: by default each device installs the
newest version on its channel by itself around 3 AM (its own time zone). A
version that fails to install or start isn't tried again for a week. For a
device without internet, **Install from a file** takes an update file
(`.raucb`) from a release. Only files signed for roomnode install.

The device downloads the update, installs it alongside the running system and
restarts into it (the screen goes blank for a few minutes). If the new
version doesn't start properly, it goes back to the previous one by itself.

### From the orchestrator

Devices installed from a roomnode image can also be updated from the orchestrator.

1. Under **Releases**, add a release: the update file's address (it must
   start with `https://`).
2. Start a rollout to all devices or to the rooms with a tag, optionally a few devices at
   a time.
3. Each device downloads the update, installs it alongside the running
   system, and restarts into it. If the new version doesn't start properly,
   the device goes back to the previous one by itself.

Devices that weren't installed from a roomnode image can't be updated this
way. A rollout skips them and marks them as such.
<!-- TODO: confirm after merge (skip wording) -->

## Device shows "Not responding"

See [Troubleshooting](troubleshooting.md#a-device-shows-not-responding).
