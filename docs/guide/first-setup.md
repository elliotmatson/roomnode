# First setup

You set up each roomnode device from its **dashboard**, a web page the device
serves itself. Use any computer, tablet or phone on the same network.

## 1. Find the dashboard address

Before it's set up, the device shows a setup screen on the TV with:

- the device's name, e.g. `roomnode-1a2b3c` (the end comes from its network
  hardware, so every device's name is different);
- the dashboard address, e.g. `http://192.168.1.50/` or
  `http://roomnode-1a2b3c.local/`;
- a QR code that opens the same address on a phone.

Type the address into a web browser, or scan the QR code.

## 2. Set the admin password

The first page you see is **Welcome to roomnode**.

1. Type the one-time setup code shown on the TV. This proves you can see the
   screen, so nobody else on the network can claim the device first.
   <!-- TODO: confirm after merge (setup code wording and placement) -->
2. Choose an **Admin password**, then **Type it again**.
3. Click **Set password**.

From then on, the dashboard asks for this password (**Log in**). Write it
down somewhere safe; [Troubleshooting](troubleshooting.md#forgot-the-password)
explains what to do if it's lost.

## 3. The overview

The dashboard opens on the overview:

- **What's on screen**: a live picture of the TV, when one is available.
- **Sources**: what the screen can show. Click one to switch to it.
- **Services**: the add-ons, and whether each one is running.
- **System**: name, network address, software version, how long it has been
  running.

## 4. Choose what the screen shows

Open **Display settings** for the resolution, rotation (including portrait),
transitions, and the idle screen. The idle screen can show a logo, a message,
and the device's name and address (**Show the device name and address**).

Open **Sources** to set up what the screen can show, e.g. a web page, a
folder of slides, or an NDI video stream. You switch between sources on the
overview, from Bitfocus Companion, or from the orchestrator.

## 5. AirPlay (screen mirroring from Apple devices)

1. In **Display settings**, turn on **Let phones and computers AirPlay to
   this screen**. Set the **AirPlay name** people will see in the list on
   their iPhone, iPad or Mac.
2. **Require a code to connect** works like an Apple TV: when someone
   connects, the TV shows a 4-digit code that they type on their device.
   Leave it on so nobody can take over the screen from the corridor.
3. **Allow AirPlay to override what's on screen**: when this is on, starting
   AirPlay replaces whatever is showing, and the screen goes back when they
   stop. When it's off, AirPlay only shows when you pick it as the source.

## 6. Add-ons

Add-ons are optional extras, such as Companion, USB sharing and UPS
monitoring. They're all off until you turn them on. See [Add-ons](add-ons.md).

## 7. Remote access with Tailscale (optional)

Tailscale is a private network, so you can reach the device from anywhere
without opening your firewall. It's also how devices reach the orchestrator.

1. Open **Tailscale** and turn on **Connect to Tailscale**. Save.
2. A **Log in to Tailscale** button appears. Click it, and sign in to your
   Tailscale account in the page that opens.
3. Back on the dashboard, Tailscale shows as connected, along with the
   device's Tailscale name.

Your Tailscale administrator can give you an **Auth key** instead, so no
login is needed. Paste it into the Tailscale page.

## 8. Join the orchestrator (optional)

To manage the device together with others, see [the orchestrator](fleet.md).
