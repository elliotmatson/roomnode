# Managing many rooms: the orchestrator

The **orchestrator** is one web dashboard for all your roomnode devices. From
it you can see every room, change settings for many rooms at once, switch
what a screen shows, and update their software.

Devices reach the orchestrator over [Tailscale](first-setup.md#7-remote-access-with-tailscale-optional),
so they can be on any network.

## Add a device

1. In the orchestrator, open **Tokens** and create an enrollment token. This
   is a one-time join code. Pick which groups the device joins, and how long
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

## Groups

A group is a label, such as "Sanctuary", "Classrooms" or "North campus". A
device can be in several groups. Use groups to find devices and to apply
settings to many rooms at once.

## Settings for many rooms

Settings can be set at three levels:

1. **Every room**: applies to all devices.
2. **A group**: applies to the devices in that group, and wins over *every
   room*.
3. **One room**: set on the device itself, or on its page in the
   orchestrator. Wins over both.

On the *every room* and group pages, each setting has a switch. Off means
"leave it to each room"; on means "set it here". Only the settings you switch
on are sent; everything else on each device stays as it was.
<!-- TODO: confirm after merge (switch wording) -->

## Presentations

A presentation is a loop of slides that rooms play on their own: pictures
and videos from **Content**, web pages, and NDI sources.

1. Upload pictures and videos in **Content**. Videos must be MP4 (H.264) or
   WebM.
2. In **Presentations**, make a presentation and add slides. Each slide
   shows for its seconds; left blank, a picture, web page or NDI source
   shows for 10 seconds and a video for its own length.
3. Choose it under **Presentation** on the *every room*, group or room
   settings page. The most specific choice wins, as with other settings.
   Choose **Nothing** to stop a room playing.

Rooms download the files, switch to the **Presentation** source, and keep
playing if the orchestrator goes offline. Rooms playing the same
presentation stay on the same slide. To show something else, pick another
source; pick **Presentation** again to go back.

## Control a room

On a device's page in the orchestrator:

- **Sources**: switch what the screen shows.
- **Identify**: shows the device's name and address in large text on its TV
  for a few seconds, so you can tell which screen is which.
- **Restart** restarts roomnode on the device; **Reboot** restarts the whole
  device. Both ask before they go ahead.
- The preview shows what's on the screen. If no TV is connected, it says
  **No screen connected**.
<!-- TODO: confirm after merge (Identify and preview wording) -->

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
2. Start a rollout to all devices or to a group, optionally a few devices at
   a time.
3. Each device downloads the update, installs it alongside the running
   system, and restarts into it. If the new version doesn't start properly,
   the device goes back to the previous one by itself.

Devices that weren't installed from a roomnode image can't be updated this
way. A rollout skips them and marks them as such.
<!-- TODO: confirm after merge (skip wording) -->

## Device shows "Not responding"

See [Troubleshooting](troubleshooting.md#a-device-shows-not-responding).
