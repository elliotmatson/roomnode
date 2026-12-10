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

## 3. Finding your way around

The dashboard has five tabs along the top:

- **Status**: a live picture of the TV, the sources to pick from, and a card
  for AirPlay, each service that's on and the device itself. **Identify**
  shows the device's name on its screen, so you can find which TV it is.
- **Screen**: the sources and their settings (AirPlay, Web page, Slides, NDI,
  Idle screen, Screen output) and the pictures stored on the device.
- **Services**: the add-ons in one list, those that are on first. Each has
  its own page: its state at the top, its settings below.
- **Device**: settings you change: General (name, time zone), Network,
  Updates, Orchestrator, Password and Restart.
- **Diagnostics**: read-only health for troubleshooting: what each player is
  doing and its output, system load, the system log, and every section's
  raw status.

The bar at the bottom always shows what's on screen, AirPlay, and the
device's addresses. The sun button switches between light and dark.

## 4. Choose what the screen shows

Under **Screen**, **Screen output** sets the resolution and rotation
(including portrait), and **Idle screen** what shows when nothing else is
picked: a clock, a logo, a message, and the device's name and address.

**Web page**, **Slides** and **NDI** set up what those sources show. Switch
between sources on the **Status** tab, from Bitfocus Companion, or from the
orchestrator. When you switch, the screen keeps showing the old source until
the new one has a picture, so viewers don't see a blank or half-drawn screen.
Then the old source fades to black and the new one fades in; **Screen output**
› **Switching between sources** sets how long that takes, or turns it into a
cut.

## 5. AirPlay (screen mirroring from Apple devices)

Under **Screen**, open **AirPlay**:

1. Turn on **Let phones and computers AirPlay to this screen**. Set the
   **AirPlay name** people will see in the list on their iPhone, iPad or Mac.
2. **Who can connect**:
   - **Anyone on the network**: no code.
   - **Code on screen, the first time a phone connects**: like an Apple TV.
     The TV shows a 4-digit code to type; that phone isn't asked again.
   - **Code on screen, every time**: a new code each time anyone connects.
     Use this so nobody can take over the screen from the corridor.
   - **A fixed code** or **A password**: the same for everyone, so it also
     works for people who can't see the screen. Phones remember it.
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
