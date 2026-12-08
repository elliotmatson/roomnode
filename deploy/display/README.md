# Display stack on Debian 13 (NUC test bench)

How a roomnode display boots:

1. **greetd** autologins the `roomnode` user on tty1 and runs
   `/usr/lib/roomnode/start-sway` → **sway** with `/etc/roomnode/sway.conf`
   (no bar, no borders, hidden cursor, black background, every new window
   parked on a hidden `rn-staging` workspace).
2. **roomnoded.service** runs as the same `roomnode` user. Its display
   manager finds sway at `/run/user/<uid>/sway-ipc.*.sock` (retrying until
   sway is up), keeps **UxPlay** (AirPlay) and the **Idle** page running in
   the background, and starts **Chromium** (web/slides) or the **NDI viewer**
   on demand. Each player's window is moved to its own workspace
   `rn-<kind>` and made fullscreen; switching source = switching workspace.
3. The Idle and Slides pages are served by roomnoded on `127.0.0.1:6791`.

## Packages

```sh
sudo apt install \
  sway greetd \
  chromium fonts-noto-core \
  uxplay avahi-daemon libnss-mdns \
  gstreamer1.0-plugins-base gstreamer1.0-plugins-good \
  gstreamer1.0-plugins-bad gstreamer1.0-libav gstreamer1.0-vaapi \
  intel-media-va-driver i965-va-driver vainfo \
  pipewire pipewire-pulse wireplumber gstreamer1.0-pipewire \
  polkitd
```

`gstreamer1.0-plugins-bad` provides `waylandsink`, which UxPlay uses
(`-vs waylandsink`). `intel-media-va-driver` gives hardware H.264/HEVC decode
on Intel NUCs from Broadwell (5th generation) on, and `i965-va-driver` on
older ones such as Haswell (H.264 only); libva picks whichever works
(`vainfo` should list VAProfileH264*). The NDI runtime and
viewer are installed by the NDI add-on, not here.

## Install

From a checkout, on the NUC:

```sh
# 1. kiosk user (no password login; greetd autologins it)
sudo useradd --system --create-home --home-dir /home/roomnode \
     --shell /bin/bash --groups video,render,input,audio roomnode
sudo loginctl enable-linger roomnode   # keep /run/user/<uid> around

# 2. agent and add-on helper binaries (build on the NUC or cross-compile:
#    GOOS=linux GOARCH=amd64)
go build -o roomnoded ./cmd/roomnoded
go build -o roomnode-helper ./cmd/roomnode-helper
sudo install -m 0755 roomnoded /usr/local/bin/roomnoded
sudo install -m 0755 roomnode-helper /usr/local/bin/roomnode-helper

# 3. display files
sudo install -d /etc/roomnode /etc/roomnode/sway.d /usr/lib/roomnode
sudo install -m 0644 deploy/display/sway.conf /etc/roomnode/sway.conf
sudo install -m 0755 deploy/display/start-sway /usr/lib/roomnode/start-sway
sudo install -m 0644 deploy/display/greetd-config.toml /etc/greetd/config.toml
sudo install -m 0644 deploy/display/50-roomnode.rules /etc/polkit-1/rules.d/50-roomnode.rules
sudo install -m 0644 deploy/display/roomnoded.service /etc/systemd/system/roomnoded.service
sudo install -m 0644 deploy/display/roomnode-helper.service /etc/systemd/system/roomnode-helper.service

# 4. slides folder (any jpg/png/webp/gif/svg, shown in name order; the
#    dashboard's Display → Media page uploads into it)
sudo install -d -o roomnode -g roomnode /var/lib/roomnode/slides

# 5. enable and go
sudo systemctl daemon-reload
sudo systemctl disable --now getty@tty1.service   # greetd owns tty1
sudo systemctl enable greetd.service roomnode-helper.service roomnoded.service
sudo systemctl enable --now avahi-daemon.service
sudo reboot
```

If another display manager (gdm, lightdm) is installed, disable it first.

## Check it works

```sh
journalctl -u roomnoded -f              # agent + player logs
journalctl -t sway -f                   # compositor
sudo -u roomnode SWAYSOCK=$(ls /run/user/$(id -u roomnode)/sway-ipc.*.sock) swaymsg -t get_tree | less
curl localhost:8080/List
curl -X POST localhost:8080/connectTo -d '{"sourceName":"Web"}'
curl -X POST localhost:8080/connectTo -d '{"sourceName":"Idle"}'
```

## Add-on helper

roomnoded runs as `roomnode`, so add-on changes (Companion, Satellite,
USB/IP, ser2net, NUT, Tailscale, Beszel) go through **roomnode-helper**, a
small root service. It listens on `/run/roomnode-helper/helper.sock`
(root:roomnode, 0660), serves only root and the `roomnode` uid, and only does
the exact systemctl, usbip/tailscale and file operations the add-ons need
(table in `internal/addons/WIRING.md`). Add-on config lives in
`/var/lib/roomnode-addons` (root-owned); generated units and drop-ins in
`/run/systemd/system`.

To add it to a bench that is already installed:

```sh
go build -o roomnode-helper ./cmd/roomnode-helper && go build -o roomnoded ./cmd/roomnoded
sudo install -m 0755 roomnode-helper roomnoded /usr/local/bin/
sudo install -m 0644 deploy/display/roomnode-helper.service deploy/display/roomnoded.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now roomnode-helper.service
sudo systemctl restart roomnoded.service
```

Check:

```sh
ls -l /run/roomnode-helper/helper.sock   # srw-rw---- root roomnode
journalctl -u roomnoded | grep roomnode-helper   # "add-on changes go through roomnode-helper"
journalctl -u roomnode-helper -f         # refused requests are logged with the reason
```

Then enable an add-on (e.g. USB/IP) in the dashboard and confirm
`systemctl status roomnode-usbipd.service`. Config previously written to
`/var/lib/roomnode/addons/<name>` is not used any more; it is re-rendered into
`/var/lib/roomnode-addons` from the stored settings at startup.

## Try it

Then AirPlay-mirror from an iPhone to the device name: with the default
rules it takes over Web/Slides/Idle and hands back when the phone stops.

Things to verify on real hardware (not covered by unit tests):

- **UxPlay connect/disconnect detection.** roomnoded treats AirPlay as
  connected when uxplay's log matches (`connection request from`,
  `Accepted IPv4 client`, `Begin streaming…`) *or* uxplay has a window
  (uxplay opens the waylandsink window when mirroring starts and closes it
  when it stops). If the switch back after the phone disconnects is slow or
  missing, capture `journalctl -u roomnoded` around a disconnect and adjust
  `uxDisconnect` in `internal/players/players.go`.
- **UxPlay flags** used: `-n <name> -nh -vs waylandsink -nohold [-s WxH]
  [-fps N] [-pin NNNN]`. Check `uxplay -h` if it refuses to start.
- **Chromium window match.** Windows are matched by PID (and by app_id
  `roomnode-<kind>` via `--class`). If the browser shows on `rn-staging`
  instead of full screen, check `swaymsg -t get_tree` for its pid/app_id.

## Settings

All under the `display` config section (see `internal/display/settings.go`):
mode (`auto`/`manual`), priority rules, output/resolution/rotation, web URL,
slides dir/interval/transition, AirPlay name/PIN/fps, NDI viewer command,
idle message, logo, background and calendar (iCal link). Pictures are
uploaded on Display → Media (/var/lib/roomnode/slides and /media). Default rules:

```
AirPlay overrides web, slides, idle
ndi lost after 5s -> Idle
airplay lost -> Idle
```
