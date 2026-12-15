# Add-ons

Add-ons are optional extras. Each has its own page in the dashboard, and all
of them are off until you turn them on. Settings marked *Advanced* can
usually be left alone.

## Bitfocus Companion

**Run Bitfocus Companion on this device.** Companion is the button-panel
software for Elgato Stream Decks. With this add-on, the device runs Companion
itself, and Stream Decks plugged into it work straight away.

- Companion is downloaded the first time you turn it on, so the device needs
  internet access then. The page shows the download's progress.
  <!-- TODO: confirm after merge (download on enable, progress wording) -->
- Open Companion's own page at the address shown on the add-on page
  (**Companion port**, normally 8000).

Companion and Satellite can't both be on; see below.

## Companion Satellite

**Run Companion Satellite.** Use this when Companion runs somewhere else, for
example on a central server. Satellite connects the Stream Decks plugged into
*this* device to that Companion.

- **Companion server**: the address of the computer running Companion.
- **Name in Companion**: how this device's buttons are labelled there.

Satellite is downloaded the first time you turn it on.
<!-- TODO: confirm after merge -->

**Companion or Satellite, not both.** Both want the same Stream Decks, so
roomnode only lets one of them be on. Turn the other one off first.
<!-- TODO: confirm after merge (exact message and where it's shown) -->

## USB/IP: share USB devices over the network

**Share USB devices over the network.** This lets another computer use a USB
device plugged into this one as if it were plugged in there, for example a
wireless presenter receiver or a USB control panel.

1. Plug the device in.
2. On the **USB/IP** page, under **USB ports to share**, tick the port it's
   in. Each port shows what's plugged in, e.g. *USB port 2-2: Logitech USB
   Receiver*.
3. Save. On the other computer, attach it with a USB/IP client.

You share a **port**, not a particular gadget. Whatever is plugged into a
ticked port is shared, including a replacement plugged in later. After a
device is unplugged and plugged back in, the other computer may need to
attach it again.

## Network serial (ser2net)

**Share serial ports on the network.** This makes a USB serial adapter (for a
projector, a video switcher or similar) reachable over the network, so
control software elsewhere can talk to it.

1. Plug the adapter in.
2. Under **Serial ports**, add a row. Pick the **Serial adapter** from the
   list, then choose a **Network port** and the device's serial settings:
   **Speed (baud)**, **Data bits**, **Parity**, **Stop bits**. The serial
   settings are in the equipment's manual.
3. Save.

Adapters are listed by the USB socket they're in. A replacement adapter
plugged into the same socket keeps working with the same settings.

## UPS server (NUT)

**Share the UPS on the network.** If a UPS (battery backup) is connected to
this device by USB, roomnode can report its status. Other computers can then
shut down safely during a power cut.

- **UPS name**: any short name.
- **Driver**: usually the USB HID driver for most UPS brands.
- **Logins for other computers**: give each computer that should watch the
  UPS a login. Set one as **Primary** if it decides when to shut down.

## Beszel agent

**Send system stats to Beszel.** Beszel is a monitoring dashboard. This sends
the device's CPU, memory, disk and temperature figures to your Beszel hub.

- **Hub address** and **Hub public key** come from your Beszel hub, when you
  add a new system there.
- **Token**: if your hub gives you one, paste it here.

## Beszel hub

**Run the Beszel hub.** The hub is Beszel's dashboard: it collects the stats
the agents send and keeps their history. One device per site is enough; it
can run on a room device alongside that room's own agent.

1. Turn it on and use **Open Beszel** (port 8090). Create the first user.
2. In the hub, **Add System** for each room: its address and the agent port
   (45876). Copy the hub's public key into that room's **Beszel agent** page.

The hub's users, systems and history stay on the device across updates. To
reach it from outside the building, share it over Tailscale (below).

## Uptime Kuma

**Run Uptime Kuma.** Uptime Kuma checks that websites, devices and services
respond, alerts you when one stops, and can publish status pages. Like the
Beszel hub, one device per site is usually enough.

1. Turn it on. The first start downloads Uptime Kuma (about 190 MB), so wait
   a few minutes before using **Open Uptime Kuma** (port 3001).
2. Create the first user, then add monitors. Kuma runs on the device's own
   network, so it can check anything in the building, including other rooms.

Uptime Kuma runs in a container (Podman) from a version fixed by each roomnode
update. Its monitors and history stay on the device across updates; a factory
reset removes them. To reach it from outside the building, share it with your
tailnet (below).

## AES67

AES67 carries audio over the network between devices such as Dante (in AES67
mode), Q-SYS, Ravenna and Livewire+. The device can send the room's sound as
a stream, and play a stream from the network in the room.

1. Turn it on and choose the **Network port** on the audio network: a wired
   port, or a [VLAN](first-setup.md#vlans) on one. The port needs a PTP hardware clock (most Intel network cards have one); ports
   without one are marked.
2. To send, turn on **Send this room's sound** and give the stream a name.
   Then choose **AES67 network** under Sources › Output › Sound output. Other
   devices find the stream by its name (SAP).
3. To receive, pick a stream under **Play a stream**. The list shows streams
   announced on the network.

The device follows the network's PTP clock (domain 0). With no other clock on
the network it becomes the clock itself, at the lowest priority. Streams are
48 kHz, 24-bit stereo with 1 ms packets, sent to an address in 239.69.x.x
unless you set one under More settings. On Dante devices, turn on AES67 mode
in Dante Controller and use the same multicast range.

## NDI support

NDI is a way to send video over the network, used by many production tools.
To show NDI sources on the screen, roomnode needs the NDI runtime from
Vizrt. Because of its licence, it isn't included: on the **NDI support**
page, accept the licence and the device downloads it.

Once it's installed, NDI streams on the network can be picked as sources.

## Tailscale

See [First setup](first-setup.md#7-remote-access-with-tailscale-optional) for
connecting.

### Sharing apps over Tailscale

The Tailscale page can share the dashboard, Companion, the Beszel hub and
Uptime Kuma on
the device's Tailscale name, with HTTPS and a certificate Tailscale issues.
Each app's own page has the same setting under **Tailscale**; the Tailscale
page notes an app that's off, and the app's page notes when Tailscale is off.

| App | Address |
|---|---|
| Dashboard | `https://<name>.<tailnet>.ts.net/` |
| Companion | `https://<name>.<tailnet>.ts.net:8443/` |
| Beszel hub | `https://<name>.<tailnet>.ts.net:10000/` |
| Uptime Kuma | `https://<name>.<tailnet>.ts.net:3443/` (Tailnet only) |

Each is **Off**, **Tailnet** (devices on your tailnet) or **Public (Funnel)**
(anyone on the internet). Public needs Funnel allowed for the device in the
tailnet policy file (the `funnel` node attribute), and HTTPS certificates
turned on for the tailnet. Funnel only allows three ports, so Uptime Kuma
can only be shared with the tailnet. The addresses appear in the Status card once
they're shared.

Under **More settings**, **Beszel hub service name** shares the hub as a
Tailscale Service instead (`https://<service>.<tailnet>.ts.net/`): one name
for the site, whichever device runs the hub. Define the service in the
Tailscale admin console first and give the device a tag (for example
`tag:roomnode`) that the service allows. A Service can't be public.

roomnode owns the device's Tailscale serve settings: saving the Tailscale
page replaces anything set by hand with `tailscale serve`.

### Subnet router and exit node

**Subnet router** lets devices on the tailnet reach a network through this
device, such as the AV network a projector or switcher is on. Turn it on and
pick the networks under **Networks**: the networks the device's ports are on
are offered (such as `10.0.42.0/24 · eno1`), and another can be added by its
address and prefix, like `192.168.10.0/24`. An address with host bits
(`192.168.10.7/24`) is saved as its network. Turned on with no networks
picked, it routes the networks its ports are on when it's saved.

**Exit node** lets devices on the tailnet send all their internet traffic
through this one.

Both need approving in the Tailscale admin console (the device's **Edit route
settings**), unless the tailnet's auto-approvers do it. Either one turns on
packet forwarding on the device; turning both off turns it off again.
