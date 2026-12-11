# roomnode

An open-source, flashable OS for room displays and AV utility boxes. Flash it to
an old Intel NUC or another x86-64 PC, open its web dashboard, and it becomes an
NDI decoder, AirPlay receiver, web kiosk or slide player, plus a home for
Companion Satellite, USB/IP, network serial, NUT and more. A Docker-hosted
orchestrator manages a whole fleet.

> **Status:** early prototype. Nothing here is ready to deploy.

## Guides

Setting up or looking after roomnode devices? Start with the
[guides](docs/guide/README.md): installing on a NUC, first
setup, add-ons, managing many rooms, and troubleshooting. They're also on
the [wiki](https://github.com/elliotmatson/roomnode/wiki), copied from
`docs/guide` by `scripts/wiki.sh` on every change.

## Goals

**Sources (what's on screen):** NDI · AirPlay mirroring · web page · presentations
(pictures, videos, web pages in a loop) · idle screen.

**Add-ons (toggle per device):** Bitfocus Companion · Companion Satellite ·
USB/IP · network serial (ser2net) · NUT server · Tailscale · Beszel agent.

**Control:** speaks a subset of the BirdDog RESTful API 2.0, so the existing
Bitfocus Companion *BirdDog Converters* module can switch sources. See
[docs/birddog-api.md](docs/birddog-api.md).

**Platforms (v1):** Intel NUC / x86-64. Raspberry Pi images were dropped:
none had been tried on hardware, and a Pi is short on CPU for NDI and on
memory for Chromium, Companion and containers together.

## Layout

| Path | What |
| --- | --- |
| `cmd/roomnoded` | Device agent: control API, display switching, web dashboard on :80 |
| `internal/birddog` | BirdDog-compatible HTTP API (:8080) and status WebSocket (:6790) |
| `internal/sources` | Source list, current selection, status fan-out |
| `internal/display` | Switches the screen; prototype calls `scripts/switch-sway.sh` |
| `scripts/` | Prototype helpers for the Debian NUC test bench |

## Try it

```sh
go test ./...
go run ./cmd/roomnoded -switch ./scripts/switch-sway.sh -ndi "CAM1 (Studio)"
curl localhost:8080/List
curl -X POST localhost:8080/connectTo -d '{"sourceName":"AirPlay"}'
```

Then add the device in Companion with the **BirdDog: Converters** module.

## Roadmap

1. Prototype on Debian: sway mode switching, AirPlay / web / slides / NDI, AirPlay override
2. Agent + web dashboard: config, add-on manager, Identify
3. Image pipeline: mkosi builds for the NUC; read-only root; RAUC A/B updates
4. Orchestrator (Docker): inventory, enrollment, config push, content, staged rollouts

## Licensing notes

The NDI runtime is never bundled: each device downloads it after the user
accepts the NDI license. UxPlay (GPLv3) is shipped unmodified as a separate
program. roomnode is not affiliated with Apple, BirdDog or Vizrt/NDI.
