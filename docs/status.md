# Status — 2026-12-08

What works, what was tested and what is stubbed after the first build-out.
`go test ./...` passes (also with `-race`), and CI (`.github/workflows/ci.yml`)
is green.

## Tested on the Debian 13 NUC

- **roomnoded runs as a systemd service** as the `roomnode` user, with greetd
  starting sway on tty1 (files in `deploy/display`).
- **BirdDog API:** `/about` (PLAY), `/List`, `GET/POST /connectTo` work with
  curl. The status WebSocket on :6790 pushes `vid_str_name`, `src_stat`,
  `vid_res` and `vid_disp` on every switch.
- **Source switching through `POST /connectTo`:** Web (Chromium kiosk),
  Slides and Idle each come up fullscreen on their own sway workspace;
  checked with `swaymsg get_tree` and grim screenshots. There was no monitor
  attached, so this used a temporary headless sway output (removed afterwards).
- **AirPlay:** UxPlay runs with `waylandsink` and is advertised over mDNS
  (seen from a Mac). Nobody has mirrored from a phone yet.
- **Dashboard (:80):** first-run setup, login and `/api/sections` work. The
  existing `satellite.service` and `beszel-agent.service` are adopted
  (shown as enabled and running) and were not restarted or changed.

## Not tested

- **Companion BirdDog module:** not run against the device. The API calls the
  module makes were checked by hand with curl and a WebSocket client only.
- **AirPlay mirroring from a real device**, and AirPlay overriding Web in practice.
- **NDI:** no runtime installed and no viewer configured.
- **Images:** mkosi, RAUC, read-only root and first boot have not been built or
  booted. A first `image.yml` run was started; see GitHub Actions.
- **Orchestrator:** the Docker image has not been built. It is tested in-process,
  including end to end with the device client.

## Known gaps and stubs

- **Add-on changes need root.** As the `roomnode` user, roomnoded can read and
  adopt units but can't write `/run/systemd/system` or run `systemctl`, so
  enabling or reconfiguring an add-on fails. Needs a privileged helper.
- **AirPlay status:** selecting AirPlay with no phone connected shows the Idle
  screen but reports `src_stat: Connected`.
- **NDI:** the viewer is an external command (`ndi_viewer_cmd`) and none ships
  yet. The SDK download and license URLs in `internal/addons/ndi` are
  unverified (TODO(verify)).
- **OIDC** is hand-written on the standard library and supports RS256 ID tokens
  only. It needs a security review before production use.
- **Orchestrator:** machine-to-machine auth to the device dashboard API is a
  TODO. The device's content URLs need a device key, so the kiosk browser can't
  load them directly yet.
- **Image:** package names, apt key fingerprints, Pi boot paths, GRUB `erofs`
  support and mkosi v25 profile behaviour are unverified (see `image/README.md`).
  Companion, Satellite, Beszel and podman are not in the image yet.
