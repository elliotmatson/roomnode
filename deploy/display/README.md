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
  intel-media-va-driver vainfo \
  pipewire pipewire-pulse wireplumber gstreamer1.0-pipewire \
  polkitd
```

`gstreamer1.0-plugins-bad` provides `waylandsink`, which UxPlay uses
(`-vs waylandsink`). `intel-media-va-driver` gives hardware H.264/HEVC decode
on Intel NUCs (`vainfo` should list VAProfileH264*). The NDI runtime and
viewer are installed by the NDI add-on, not here.

## Install

From a checkout, on the NUC:

```sh
# 1. kiosk user (no password login; greetd autologins it)
sudo useradd --system --create-home --home-dir /home/roomnode \
     --shell /bin/bash --groups video,render,input,audio roomnode
sudo loginctl enable-linger roomnode   # keep /run/user/<uid> around

# 2. agent binary (build on the NUC or cross-compile: GOOS=linux GOARCH=amd64)
go build -o roomnoded ./cmd/roomnoded
sudo install -m 0755 roomnoded /usr/local/bin/roomnoded

# 3. display files
sudo install -d /etc/roomnode /etc/roomnode/sway.d /usr/lib/roomnode
sudo install -m 0644 deploy/display/sway.conf /etc/roomnode/sway.conf
sudo install -m 0755 deploy/display/start-sway /usr/lib/roomnode/start-sway
sudo install -m 0644 deploy/display/greetd-config.toml /etc/greetd/config.toml
sudo install -m 0644 deploy/display/50-roomnode.rules /etc/polkit-1/rules.d/50-roomnode.rules
sudo install -m 0644 deploy/display/roomnoded.service /etc/systemd/system/roomnoded.service

# 4. slides folder (any jpg/png/webp/gif/svg, shown in name order)
sudo install -d -o roomnode -g roomnode /var/lib/roomnode/slides

# 5. enable and go
sudo systemctl daemon-reload
sudo systemctl disable --now getty@tty1.service   # greetd owns tty1
sudo systemctl enable greetd.service roomnoded.service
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
idle message/logo. Default rules:

```
AirPlay overrides web, slides, idle
ndi lost after 5s -> Idle
airplay lost -> Idle
```
