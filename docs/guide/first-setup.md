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

- **Status**: **Live** (a picture of the TV and what it's showing), the
  **Source** to pick (built-in sources, then any NDI sources on the network)
  and the **Services** that are on. **Identify** shows the device's name on
  its screen, so you can find which TV it is; the button stays lit while it
  does.
- **Sources**: one page per source and its settings: Live, AirPlay, Web
  page, Presentations, NDI, Idle screen, Output and Phone remote.
- **Services**: the add-ons in one list, those that are on first. Each has
  its own page: its state at the top, its settings below.
- **Device**: settings you change: General (name, time zone), Network,
  Updates, Nearby rooms, Orchestrator, Password and Restart.
- **Diagnostics**: read-only health for troubleshooting: what each player is
  doing and its output, system load, CPU temperature and fan speed, the
  system log, and every section's raw status.

The bar at the bottom always shows what's on screen, AirPlay, and the
device's addresses. The sun button switches between light and dark. On a
phone, the rows of tabs scroll sideways; a faded edge means there are more.

### Saving changes

Settings pages save when you click **Save**. Until then, each changed field
has an amber edge, **● Unsaved changes** shows next to **Save**, and
**Revert** puts everything back. Leaving the page with unsaved changes asks
first.

### Network

**Device → Network** lists every network port with its link (**Connected**,
**No cable**), address, speed and hardware address. Each port has its own
settings below that:

- **IP address**: **Automatic (DHCP)**, **Fixed address** (address with its
  prefix, like `192.168.1.50/24`, gateway and DNS servers) or **Off**.
- **Main port** (on devices with more than one port): when several are
  connected, internet traffic goes out this one. **Automatic** prefers wired
  ports over Wi-Fi.
- **Wi-Fi** (on devices with a Wi-Fi adapter): pick a **Network** from the
  list of networks nearby, or **Other network…** for one that doesn't show
  its name, and type its **Password** (blank for an open network). WPA2 and
  WPA3 networks work; networks that need a username (802.1X) don't yet. Set
  **Country** so the adapter uses the channels allowed where you are. The
  list of nearby networks refreshes when you reload the page.

Use a cable where you can. Wi-Fi is fine for AirPlay, web pages and slides,
but NDI video needs a wired connection to play smoothly.

#### VLANs

To put one device on separate control, audio and video networks with a single
cable, give its wired port VLANs. The switch port must carry them as *tagged*
VLANs.

1. In the port's settings, type the VLAN IDs under **VLANs**, e.g. `20 30`,
   and save. The port's other settings are for its untagged network.
2. Each VLAN now has its own settings below the port. Give it a **Name**, such
   as Audio, and an IP address (**Automatic (DHCP)** or **Fixed address**).
3. Choose where it's used: a VLAN is listed next to the ports under **Network
   port** on the AES67 page. NDI sources and Companion computers are found on
   every network by themselves.

Internet traffic doesn't use a VLAN, even when its DHCP server offers a
gateway, unless you pick that VLAN as the **Main port**. If everything is
tagged, set the port's own **IP address** to **Off**: it then only carries the
VLANs, and internet traffic uses one of them.

The dashboard answers on every network the device has an address on. To remove
a VLAN, take its ID off the list.

After any network change, open the dashboard at the device's new address
within 3 minutes and click **Keep these settings**; if you don't, the old
settings come back. So a typo can't leave the device unreachable.

## 4. Choose what the screen shows

Switch between sources on **Status** or **Sources › Live**, from Bitfocus
Companion, or from the orchestrator. When you switch, the screen keeps
showing the old source until the new one has a picture, so viewers don't see
a blank or half-drawn screen.

Each source has its own page under **Sources**:

- **Web page**: the **URL** to show, its **Zoom** (50–200%, for pages built
  for a smaller or bigger screen), and **Refresh**, which reloads the page
  every minute up to once a day (for dashboards that don't update
  themselves). Zoom and Refresh never apply to the test pattern.
- **Presentations**: pictures shown in a loop by the **Presentation**
  source. The room can have several of its own; **New presentation** makes
  one. On a presentation's page, upload pictures (they play in the order
  shown; ↑ and ↓ move one), set **Seconds per picture**, the
  **Transition** and **Scaling**: **Fit** shows the whole picture (with
  bars if its shape differs from the TV's), **Fill** crops it to cover the
  screen, **Stretch** distorts it to cover the screen. A picture's own
  scaling, under its name, overrides the presentation's. **Advance** set to **Manual** stays on each picture until
  someone presses Next (on a phone, the dashboard or the orchestrator); it
  starts at the first picture each time the presentation comes on.
  **Add stream** adds a live HLS stream (an address ending in `.m3u8`),
  muted until you set its **Sound** to **Sound on**; if it won't play, the screen shows black and the problem is
  listed at the top of the Presentations page.
  **Add placeholder** holds a place for a picture you don't have yet,
  with a note saying what it will be; the screen skips it until **Add
  picture** on it puts a picture in its place. A preview at the top steps through the pictures with ‹
  and ›. Each picture's switch turns it off to skip it without deleting
  it. **Schedule** chooses what plays when: lines for days of the week or
  for dates, each with a start and end time and a presentation (or
  Nothing), and what plays at **Any other time**. **This week** draws the
  next seven days. The room follows its own schedule whenever the
  orchestrator doesn't choose what plays. Presentations from the
  orchestrator are listed too, but are changed there. The storage bar shows how much room is left on the device.
  **Keep free** is how much space downloads and uploads leave free (1 GB
  unless changed). When space runs out, presentations playing later give
  way to ones playing sooner. Anything stopping a presentation playing (a
  download that failed, not enough space) is listed under **Problems** at
  the top of the page.
  **Export** on a presentation downloads it as a `.zip` file with its
  pictures and videos; **Import** under the list makes a presentation from
  such a file, from another room or the orchestrator.
  (Pictures uploaded to the old Slides page became a presentation named
  "Slides" on update.)
- **NDI**: a card for each NDI source found on the network, with the
  computer it comes from and its address; the one on screen also shows its
  resolution and frame rate. **Show** puts it on screen, and **Refresh**
  looks again. Like a BirdDog, the device remembers every source it has
  seen, even after a restart: one that goes away stays listed as
  **Offline** with when it was last seen, and can still be picked. The
  screen then shows "No signal" with the source's name until the picture
  comes back. **Forget** removes an offline source, and **Forget offline**
  removes them all. NDI needs NDI's own software: accept its license on this page
  and save, and the device downloads it (about 70 MB).
- **Phone remote**: lets someone in the room control the screen from a
  phone: Previous, Pause and Next, play a presentation for a while, switch
  source, and Back to schedule. It's off until you turn it on here. **Pair
  a phone** shows a QR code and a six-digit code on the TV for 2 minutes; a
  phone on the same network that scans it (or opens the address shown and
  types the code) can control this screen until the end of the day. **Sign
  out phones** ends that early. Signed in to the dashboard, open
  `/remote/` and no code is needed. Nothing needs the internet.
- **Idle screen**: what shows when nothing else is picked: a clock, plus a
  **Message** and a **Calendar** (each with a switch), a **Logo**, a
  **Background**, and the device's name and address. Pick the logo and
  background from thumbnails; **Upload** adds your own picture, and the ×
  on an uploaded one deletes it. The background can also be a built-in
  colour or pattern, including the Mesquite Labs trace pattern in several
  colours.
- **Output**: the **Resolution** (from the list of modes the TV reports, or
  Automatic), **Rotation** (including portrait), **Flip horizontally** (left to
  right, for rear projection) and **Flip vertically** (top to bottom).
  **Sound output** picks where sound goes: the TV over HDMI, the headphone
  jack, or a network output; **Automatic** leaves it to the device, which
  usually picks the TV. **Volume** is the device's own level (100% leaves
  the TV's volume in charge). **Level** shows what the room is hearing, left
  and right, after the volume; it's also on the Live card. The old
  picture stays up until the new one is ready: a web page is shown once it has
  loaded (or after 15 seconds).

## 5. AirPlay (screen mirroring from Apple devices)

Under **Sources**, open **AirPlay**:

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

1. Open **Tailscale** and click **Connect**.
2. Click **Log in to Tailscale**, and sign in to your Tailscale account in
   the page that opens.
3. If your tailnet approves new devices first, the page says so: approve the
   device in the admin console.
4. The page updates by itself and shows the device's Tailscale name and
   addresses.

With an auth key from your Tailscale administrator, no login is needed: open
**Use an auth key instead**, paste it, and click **Connect with this key**.
**Start over** gets a fresh login link; **Disconnect** leaves the tailnet.

## 8. Copy from a nearby room (optional)

To set a room up like another one on the same network, open **Device →
Nearby rooms** on the room you're setting up. It lists the rooms it finds.

1. Press **Pair** next to the room to copy from. That room shows a 6-digit
   code on its screen, and on its own dashboard under Nearby rooms.
2. Enter the code and press **Pair**.
3. Tick the presentations and settings to copy, then **Copy to this room**.

Copying is one way and one time: the other room is never changed, and later
changes there aren't copied unless you copy again. Settings come in groups
(Idle screen, Web page, AirPlay, Screen output, Phone remote, Software
update, Time zone, Companion Satellite); a room's name, network, passwords
and orchestrator are never copied. Groups the orchestrator sets on this
room are marked **Orchestrator** and can't be ticked.

Under **This room**, the switch lets other rooms pair with this one (on
unless turned off), and **Paired rooms** lists the rooms that can copy from
it, each with **Remove**.

## 9. Join the orchestrator (optional)

To manage the device together with others, see [the orchestrator](fleet.md).
