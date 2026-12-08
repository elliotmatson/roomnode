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
  (seen from a Mac). Selecting AirPlay with nothing mirroring shows the Idle
  screen and reports `src_stat: No Source`. Nobody has mirrored from a phone yet.
- **Dashboard (:80):** grouped pages (Display, Services, System) with real
  forms, a live overview with a screen preview, and password change. First-run
  setup, login and `/api/sections` work. The
  existing `satellite.service` and `beszel-agent.service` are adopted
  (shown as enabled and running) and were not restarted or changed.

## Not tested

- **Companion BirdDog module:** not run against the device. The API calls the
  module makes were checked by hand with curl and a WebSocket client only.
- **AirPlay mirroring from a real device**, and AirPlay overriding Web in practice.
- **NDI:** no runtime installed and no viewer configured.
- **Images:** the NUC, Pi 4 and Pi 5 images and signed RAUC bundles build in
  CI (image.yml run 48102567140), but none has been flashed or booted. GRUB
  squashfs boot, Pi tryboot, the initramfs overlays, RAUC install and rollback,
  data-partition growth and first boot are all unverified.
- **Orchestrator:** tested in-process, including end to end with the device
  client. CI builds its Docker image and checks `/healthz` in a container;
  nothing has run against it from a real device yet.

## Known gaps and stubs

- **Add-on changes go through a root helper.** roomnoded runs as `roomnode`,
  so it sends add-on changes to `roomnode-helper.service` (root) over
  `/run/roomnode-helper/helper.sock` (`-addon-helper`). The helper serves only
  root and the `roomnode` uid, and allows only the add-on units, the exact
  usbip/tailscale/version commands and the exact add-on files, modes and unit
  bodies (see `internal/addons/WIRING.md`). Unit tests cover the allowlist,
  path and symlink escapes, peer-credential refusal and a socket round trip.
  On the NUC, enabling USB/IP from the dashboard wrote and started
  `roomnode-usbipd.service` through the helper, disabling it removed the unit,
  and a non-roomnode user was refused at the socket. Still untested: usbipd
  isn't installed on the NUC, Tailscale/NUT/ser2net/Companion haven't been
  enabled through it, and SO_PEERCRED wasn't exercised by a wrong-uid
  roomnode-group member. Limits: Companion's container image and binary launcher run
  as root by design (the launcher must be root-owned), and a Satellite
  `config_path` other than `/home/satellite/satellite-config.json` is refused.
- **NDI:** the viewer is an external command (`ndi_viewer_cmd`) and none ships
  yet. The SDK download URL answers (HTTP 200, ~67 MB) but the archive's
  layout is unchecked, because downloading it means accepting NDI's license.
  NDI has no web page for the SDK license (it ships inside the SDK), so the
  dashboard links to docs.ndi.video's SDK licensing page.
- **Sign-in:** the device dashboard uses a local admin password only. OIDC
  settings are ignored and dropped on devices (`auth.AllowOIDC` is false);
  the OIDC code stays for the orchestrator.
- **Orchestrator:** machine-to-machine auth to the device dashboard API is a
  TODO. The device's content URLs need a device key, so the kiosk browser can't
  load them directly yet.
- **Image:** see the verified and unverified lists in `image/README.md`. Companion,
  Satellite, Beszel and podman are not in the image yet.

## Orchestrator deployment (Komodo, Grace instance)

- Image `ghcr.io/elliotmatson/roomnode-orchestrator:main` (public), published by `.github/workflows/orchestrator-image.yml` on pushes to main.
- Komodo stack `roomnode-orchestrator` on server `and-docker`. Komodo pulls and redeploys automatically when the image updates.
- Admin password: the Komodo secret variable `ROOMNODE_ADMIN_PASSWORD`.
- Data: named volume `orchestrator-data` at /data.
- Reachable only at https://roomnode.tail48658.ts.net (tsdproxy). Port 8443 is published on the Docker host's loopback only (since 2026-12-08), so the plain-HTTP LAN address no longer works. `ROOMNODE_PUBLIC_URL` is set to the tailnet URL.
- `/healthz` returns 200 on the host.
- Devices reach it over Tailscale: turn on the Tailscale add-on, then set Fleet → Orchestrator URL to https://roomnode.tail48658.ts.net. The LAN port is blocked from the device VLAN (10.0.42.x).
- Tested 2026-12-08: the NUC joined the tailnet with the add-on's login link (no auth key) and enrolled with the orchestrator over Tailscale. It shows as dev_75ad57085be69ce5 with its config applied.
