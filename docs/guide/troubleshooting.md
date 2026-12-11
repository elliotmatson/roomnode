# Troubleshooting

## No picture on the TV

1. Check the TV is on and set to the right HDMI input.
2. Use a different HDMI port on the device or the TV, or a different cable.
3. Plug the TV in **before** turning the device on, then restart the device
   (unplug the power for a few seconds).
4. If the dashboard still works, open **Sources** › **Output** and check
   **Resolution**. Set it back to **Automatic** if you changed it. The
   **Diagnostics** tab shows what each player is doing and the system log.

## Can't find the dashboard

1. Make sure your computer is on the same network as the device: same
   building network, not guest Wi-Fi.
2. Use the address shown on the TV's setup or idle screen. To show it on
   the idle screen, turn on **Show the device name and address**.
3. Try `http://roomnode-xxxxxx.local/`, using the device's name. Some
   networks block `.local` names; use the number address (e.g.
   `http://192.168.1.50/`) instead.
4. If the device uses Tailscale, its Tailscale address works from anywhere
   on your tailnet.

## Forgot the password

There's no password recovery. Choose one:

- **Factory reset:** this erases the settings and keeps the software. It
  needs someone who can still log in over SSH (the admin's keys) to create
  the file `/data/factory-reset` and restart the device. The device comes up
  as new, with the setup screen.
  <!-- TODO: confirm after merge (a dashboard or on-device reset option) -->
- **Reinstall:** install it again from the USB stick (NUC) or rewrite the SD
  card (Pi). See the install guides.

## The device is hot or loud

**Diagnostics** › **System** shows the CPU temperature and how fast the fan
turns; **Sensors** lists every reading. roomnode can't set the fan: the
NUC's firmware runs it. To change how it behaves, restart the device, press
**F2** for the BIOS setup, and choose a fan profile under **Cooling**
(Quiet, Balanced or Cool). Make sure the vents aren't blocked.

## The installer doesn't appear

The installer only appears when the NUC **started from the USB stick** and has
an **internal disk of 8 GB or more**.

1. **It started from its internal disk instead.** Restart, press **F10**, and
   pick the USB stick.
2. **It doesn't start from the stick at all.** Check that Secure Boot is off
   (**F2** setup), and rewrite the stick.
3. **The TV shows the normal roomnode screen from the stick.** The NUC didn't
   find an internal disk it can use: none, or one under 8 GB. Check that a
   drive is fitted.
4. The installer doesn't support some very new disks that use 4K sectors. It
   says so on screen.

## The Tailscale login link

After you turn Tailscale on, a **Log in to Tailscale** button appears on its
page.

- If there's no button, wait a few seconds and reload the page.
- The link only works once and expires after a while. If it doesn't work,
  turn Tailscale off and on again, save, and use the new link.
- Sign in with the Tailscale account your organisation uses, or the device
  joins someone's personal tailnet.

## A device shows "Not responding"

The orchestrator hasn't heard from the device for a while.

1. Check the device is on, and that its network cable is plugged in (or,
   on Wi-Fi, that the network it joined is in range).
2. Open the device's own dashboard. On the **Orchestrator** page, check the
   status message.
3. Check Tailscale on the device's dashboard is connected.
4. If its status says a setting from the orchestrator was refused, fix that
   setting in the orchestrator (the message says which). The device keeps
   working with its other settings in the meantime.
   <!-- TODO: confirm after merge -->
5. If the device says it isn't enrolled, create a new enrollment token and
   join it again (see [the orchestrator](fleet.md#add-a-device)).

## A web page doesn't update or looks the wrong size

- Pages that don't update themselves (some dashboards and calendars) can be
  reloaded on a timer: **Sources** › **Web page** › **Refresh**. The browser
  keeps running, so the page reloads without the screen going blank.
- Text too small or too big on the TV: change **Zoom** on the same page.
  The test pattern always shows at 100%.
