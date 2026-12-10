# roomnode image pipeline

Builds flashable disk images and signed A/B update bundles for:

| Target | Hardware | Arch | Boot chain | RAUC bootloader backend |
| --- | --- | --- | --- | --- |
| `nuc` | Intel NUC / any x86-64 UEFI PC | amd64 | UEFI → GRUB (`EFI/BOOT/BOOTX64.EFI`) → kernel from rootfs slot | `grub` |
| `pi4` | Raspberry Pi 4 | arm64 | EEPROM → `autoboot.txt` → boot slot (FAT) → rootfs slot | `custom` (firmware tryboot) |
| `pi5` | Raspberry Pi 5 | arm64 | same as pi4 | `custom` (firmware tryboot) |

Base: Debian 13 (trixie), built with [mkosi](https://github.com/systemd/mkosi)
(CI pins v25.3). Updates: [RAUC](https://rauc.io) verity bundles.

> **Status: builds in CI, not yet booted.** The `image` workflow builds the
> disk image and a dev-key-signed RAUC bundle for every target (run
> [48102567140](https://github.com/elliotmatson/roomnode/actions/runs/48102567140)).
> Nothing has been flashed or booted on hardware yet. Boot-time behaviour
> (GRUB/tryboot, the initramfs overlays, RAUC install and rollback) is still
> unverified; see [Unverified assumptions](#unverified-assumptions).

## Layout

```
image/
  build.sh                 build one disk image (wraps mkosi)
  deploy-map.txt           which files from deploy/* go where in the image
  mkosi/
    mkosi.conf             base: Debian trixie, packages, format=disk
    mkosi.postinst.chroot  initramfs, boot staging, strip per-device state
    mkosi.extra/           files for every target (units, scripts, configs)
    mkosi.sandbox/         extra apt repo (Tailscale) for the build
    mkosi.conf.d/
      10-nuc/              profile nuc: packages, GPT layout, grub.cfg, RAUC conf
      20-pi/               profiles pi4+pi5: RPi repo, layout, tryboot backend
      21-pi4/, 22-pi5/     kernel flavour + RAUC compatible
  rauc/
    make-bundle.sh         build + sign a .raucb from the split partitions
    gen-dev-keys.sh        development CA + signing key (gitignored)
    hook-pi.sh             bundle hook: retarget cmdline.txt per boot slot
  scripts/
    fetch-apt-keys.sh      fetch + fingerprint-check third-party apt keys
    lint.sh                sh -n + shellcheck on every script here
    test-tryboot-backend.sh  simulates Pi A/B update, success and rollback
```

## Building locally (Linux only)

Requirements: Linux with unprivileged user namespaces (on Ubuntu 24.04:
`sudo sysctl kernel.apparmor_restrict_unprivileged_userns=0`), mkosi v25,
Go (version from `go.mod`), `rauc`, `gpg`, `curl`, `openssl`. mkosi builds its
own tools tree (Fedora 43, `ToolsTreeDistribution=fedora`), so systemd-repart,
mksquashfs, mkfs.erofs etc.
do not need to be on the host. Building `pi4`/`pi5` on x86-64 needs
qemu-user-static + binfmt (`apt install qemu-user-static binfmt-support`);
an arm64 machine builds them natively and much faster.

```sh
image/rauc/gen-dev-keys.sh     # once: dev signing keys in image/rauc/keys/dev
image/build.sh nuc             # -> image/mkosi/mkosi.output/roomnode-nuc*.raw
image/rauc/make-bundle.sh nuc  # -> .../roomnode-nuc-<version>.raucb
# or: make image TARGET=pi5 && make bundle TARGET=pi5
```

`build.sh` cross-compiles `roomnoded` and the root helper `roomnode-helper`
(`CGO_ENABLED=0`, `GOARCH` per target), stages them in `/usr/bin` (+
`/usr/local/bin` symlinks, which `deploy/display/roomnoded.service` and
`roomnode-helper.service` use; both units are enabled), installs the RAUC keyring, installs
other components' files per `deploy-map.txt` and any `deploy/*/rootfs/` trees,
then runs `mkosi --profile <target>`. `VERSION` (default `git describe`)
becomes `IMAGE_VERSION` in `/usr/lib/os-release` and the bundle version.

## Installing

- **NUC:** two ways onto a USB stick, both ending at the same installer:
  - the **installer ISO** (`roomnode-nuc-*.iso`): copy it onto a
    [Ventoy](https://www.ventoy.net) stick as a file, or write it with
    balenaEtcher, Raspberry Pi Imager ("Use custom") or `dd`. It runs
    roomnode from memory (needs 4 GB of RAM or more), so nothing is read
    from the stick after the first minute; see "Installer ISO" below.
  - the **disk image** (`roomnode-nuc-*.img.xz`), written to a stick of 8 GB
    or more with balenaEtcher, Raspberry Pi Imager or
    `xzcat roomnode-nuc-*.img.xz | sudo dd of=/dev/sdX bs=4M conv=fsync`.
    The stick is a complete roomnode disk. Ventoy can't start it.

  In the NUC's firmware setup (F2) turn off Secure Boot (GRUB is not
  signed), then start from the stick (F10 boot menu). Plug in a keyboard.

  Before the kiosk starts, the **installer** (`cmd/roomnode-installer`,
  `roomnode-installer.service`) lists the NUC's internal disks. Type a
  disk's number, then `ERASE`, and it:
  1. gives the disk the roomnode partition layout (fresh partition UUIDs,
     data partition filling the disk);
  2. copies the boot partition and the system (the stick's running slot, or
     the ISO's image), verifying both by reading them back, resets the boot
     state to slot A and clears slot B;
  3. creates an empty data partition (the device starts fresh: new
     machine-id, first-run setup);
  4. adds a "roomnode" UEFI boot entry first in the boot order, and sets it
     as the next boot (BootNext), so the restart goes to the disk even if
     the firmware prefers USB;
  5. waits for the stick to be pulled out, then restarts from the disk.

  Pressing Enter without a number runs roomnode from the stick instead (from
  the ISO: from memory, and nothing is kept); so does booting with
  `roomnode.noinstall` on the kernel command line. The installer is only
  offered when the system started from a USB or removable disk or from the
  ISO, and an internal disk of 8 GB or more exists. USB and removable disks
  are never offered as targets, so a Ventoy stick is safe. A 4K-sector
  target disk is refused for now.

  If the installer was started with a serial console (`console=ttyS*`), the
  installed system keeps it (grubenv `EXTRA_CMDLINE`, appended by
  `grub.cfg`).

  **Installer ISO** (`image/scripts/make-iso.sh`, built by `build.sh nuc`):
  a hybrid ISO made by `grub-mkrescue` (UEFI only) holding the image's own
  kernel and initramfs plus two extra initramfs pieces: the boot partition
  and the partition layout (gzip'd), and the root squashfs (just the
  squashfs, not the whole 3 GB slot) in 64 MB pieces. GRUB loads them all,
  and `local-top/roomnode-live` in the initramfs moves them to
  `/run/roomnode-live` and attaches the root as `/dev/loop0` (`root=` on the
  ISO's command line). `roomnode.live` also makes `local-bottom/roomnode`
  keep `/var` in memory and ignore any `roomnode-data` partition, such as
  one left on the disk by an earlier install, and the command line masks
  `efi.mount` and `systemd-repart.service` for the same reason, and
  `rauc.service`, which has no slot to run from. Ventoy works
  because nothing after GRUB reads the ISO: Ventoy lets GRUB see the ISO as
  a CD, but the running Linux system can't.
- **Pi 4 / Pi 5:** flash the `.img.xz` with Raspberry Pi Imager ("Use custom")
  or `dd` to an SD card / NVMe. There is no installer: the card is the
  system. The EEPROM must be recent enough for GPT boot and `tryboot_a_b`
  (Pi 4: 2023 or later; update with `rpi-eeprom-update` from Raspberry Pi OS
  first if unsure). Pi 5 ships with a new-enough EEPROM.

On first boot the data partition grows to fill the disk, the device names
itself `roomnode-xxxxxx` (last 6 hex digits of the wired MAC), generates SSH
host keys, and the console shows:

```
  roomnode roomnode-1a2b3c
  Dashboard:  http://192.168.1.50/   or   http://roomnode-1a2b3c.local/
  First run? Open the dashboard from a computer on the same network ...
```

(tty1 belongs to the kiosk via greetd; the banner is on the other VTs and on
any serial console. The idle screen can read the name from
`/run/roomnode/hostname`.)

## Partition layout

All GPT. Partition *labels* are the stable interface: the kernel command line,
fstab and RAUC use `/dev/disk/by-partlabel/...`. On the NUC, GRUB passes the
booted slot's `PARTUUID=` instead, and the initramfs picks the data partition
on the same disk as the root slot, so a second roomnode disk (such as the
installer stick) doesn't confuse booting. The ESP mount and RAUC still go by
label: don't install updates while two roomnode disks are attached.

**nuc**

| # | Label | FS | Size | Purpose |
| - | --- | --- | --- | --- |
| 1 | `roomnode-esp` | vfat | 256 MB | GRUB, `grub.cfg`, `grubenv` (slot state). Mounted at `/efi`. |
| 2 | `roomnode-root-a` | squashfs (gzip) | 3 GB | rootfs slot A, incl. `/usr/lib/roomnode/kernel/{vmlinuz,initrd.img}` (not `/boot`: repart leaves it out because of the ESP) |
| 3 | `roomnode-root-b` | (empty) | 3 GB | rootfs slot B |
| 4 | `roomnode-data` | ext4 | 256 MB → rest of disk | persistent data |

**pi4 / pi5**

| # | Label | FS | Size | Purpose |
| - | --- | --- | --- | --- |
| 1 | `roomnode-autoboot` | vfat | 32 MB | `autoboot.txt` only. Mounted at `/autoboot`. |
| 2 | `roomnode-boot-a` | vfat | 256 MB | boot slot A: firmware, kernel, initramfs, DTBs, overlays, `config.txt`, `cmdline.txt` |
| 3 | `roomnode-boot-b` | vfat | 256 MB | boot slot B |
| 4 | `roomnode-root-a` | EROFS (lz4hc) | 3 GB | rootfs slot A |
| 5 | `roomnode-root-b` | (empty) | 3 GB | rootfs slot B |
| 6 | `roomnode-data` | ext4 | 256 MB → rest of disk | persistent data |

Minimum disk: 8 GB (16 GB+ recommended).

## Read-only root and writable state

The root filesystem is a compressed read-only image written by RAUC as a raw
slot: EROFS on Pi, squashfs on x86-64 (see
[why squashfs on the NUC](#nuc-why-grub-not-raucs-efi-backend)). Both are
read-only by construction. The initramfs
(`/etc/initramfs-tools/scripts/local-bottom/roomnode`) then sets up:

| Path | What | Persistent? |
| --- | --- | --- |
| `/` | EROFS (Pi) / squashfs (NUC) slot | read-only |
| `/data` | data partition | yes |
| `/var` | overlay: image `/var` + `/data/overlay/var` | yes |
| `/etc` | overlay: image `/etc` + tmpfs | **no**: every boot starts from the image's `/etc` |
| `/etc/machine-id` | copied from `/data/state/machine-id` (generated on first boot) | yes |
| `/home` | symlink to `/var/home` | yes |

Consequences for other components (please read):

- **Store config in `/var/lib/roomnode`** (owned by the `roomnode` user;
  `roomnoded.service` uses `StateDirectory=roomnode`; the root
  `roomnode-helper.service` keeps add-on config in `/var/lib/roomnode-addons`
  and its socket in `/run/roomnode-helper/`, separate from `/run/roomnode`) and re-apply it at
  startup. Anything written to `/etc` is gone after a reboot — this is
  deliberate, so updates never fight stale config files. `internal/addons`
  already re-applies units into `/run/systemd/system` on every start, which
  fits; `systemctl enable` symlinks in `/etc` are likewise re-created per boot.
- OS-owned state lives in `/var/lib/roomnode-os` (root): SSH host keys,
  `ssh/authorized_keys/<user>`, update confirmation, Pi tryboot state.
- Hostname: write the desired name to `/var/lib/roomnode/hostname`; it is
  applied at the next boot (`roomnode-hostname.service`). Otherwise
  `roomnode-xxxxxx`.
- NetworkManager keeps connections in `/var/lib/NetworkManager/system-connections`.
- Journal: persistent in `/var/log/journal`, capped at 64 MB.
- Factory reset: `touch /data/factory-reset && reboot` wipes `/var` and the
  machine-id (the agent should expose this in the dashboard).
- If the data partition can't be mounted the device still boots with a
  tmpfs `/var` and logs a failure, so the dashboard can say so.

Users: `roomnode` (uid/gid 900, groups video/render/audio/input, home
`/home/roomnode`, lingering) is created at build time from
`/usr/lib/sysusers.d/roomnode.conf` so UIDs are fixed in the read-only
`/etc/passwd`. Root has no password. SSH is key-only; host keys are generated
per device (the image build deletes Debian's baked-in ones).

## A/B updates

### Slots and system.conf

`/etc/rauc/system.conf` per target (`mkosi.conf.d/*/mkosi.extra/etc/rauc/`):

- `compatible=roomnode-nuc` / `roomnode-pi4` / `roomnode-pi5` — a bundle only
  installs on its own target.
- `rootfs.0`/`rootfs.1` = root-a/root-b, `type=raw`, bootnames `A`/`B`; on Pi
  also `boot.0`/`boot.1` (`type=vfat`, children of the rootfs slots, so a
  boot+root pair always updates together).
- `bundle-formats=-plain` (verity bundles only), keyring `/etc/rauc/keyring.pem`,
  RAUC state in `/var/lib/rauc`.
- The booted slot is read from `rauc.slot=A|B` on the kernel command line.

### NUC: why GRUB (not RAUC's `efi` backend)

RAUC's `efi` backend switches slots by editing UEFI `BootOrder`/`BootNext`
NVRAM entries. A dd-flashed image has no NVRAM entries, so first boot would
need to create them, and cheap firmware handles NVRAM badly. The `grub`
backend keeps all state in a file on the ESP (`grubenv`), works from the
removable-media path with zero NVRAM setup, and is RAUC's most-used x86
integration. The kernel and initrd are read from the rootfs slot itself, so
one raw rootfs image updates kernel and userspace atomically and the ESP
never changes during updates.

**Why the NUC rootfs is squashfs, not EROFS.** The first CI build failed with
`grub-mkimage: cannot open /usr/lib/grub/x86_64-efi/erofs.mod`: Debian's
GRUB 2.12 is built without EROFS support. The smallest robust fix was to
format the x86-64 root slots as squashfs, which GRUB reads with its
long-standing `squash4` module (gzip, the mksquashfs default, plus
`xzio`/`lzopio` are in the GRUB image). Nothing else changes: the slot is
still a raw read-only image for RAUC, the initramfs loads `squashfs`, and
`grub.cfg` passes `rootfstype=squashfs`. The alternative — copying each
slot's kernel and initrd to the ESP or per-slot boot partitions — would have
needed a RAUC hook or extra slots and a second place for slot state to drift.
The Pi keeps EROFS because its firmware loads the kernel from the FAT boot
slot and never reads the root filesystem.

`grub.cfg` implements RAUC's `ORDER` / `<slot>_OK` / `<slot>_TRY` contract:
booting a slot sets its `_TRY=1`; `rauc status mark-good` resets it. A slot
that was tried and not marked good is skipped next boot → fallback.

### Pi: why firmware tryboot (not U-Boot)

The Pi firmware supports A/B natively: `autoboot.txt` on partition 1 has a
normal `boot_partition` and a `[tryboot]` one used only after
`reboot "0 tryboot"`. That is one-shot by design: if the new slot hangs, the
next (watchdog) reboot returns to the committed slot. No U-Boot to build and
maintain per board, and Raspberry Pi's own kernels/firmware boot exactly as
designed. `/usr/lib/roomnode/rauc-tryboot-backend` maps RAUC's custom-backend
calls onto this:

| RAUC call | Effect |
| --- | --- |
| `set-primary <other>` (after install) | `[tryboot] boot_partition=<other>`; writes `0 tryboot` to `/run/systemd/reboot-param` so the next `systemctl reboot` is a tryboot |
| `set-state <booted> good` during a tryboot | commits: `[all] boot_partition=<booted>` |
| `set-primary <booted>` | commits directly, cancels a pending tryboot |
| `get-primary` / `get-state` / `get-current` | from `autoboot.txt`, `/var/lib/roomnode-os/rauc/`, `rauc.slot=` |

The boot image in a bundle is built for slot A; the bundle hook
(`rauc/hook-pi.sh`, `slot-post-install`) rewrites `cmdline.txt` to
`root-b`/`rauc.slot=B` when it lands in `boot.1`.

### Update flow

1. `rauc install roomnode-<target>-<ver>.raucb` (later: triggered by the
   agent/orchestrator). RAUC verifies the signature against the keyring,
   writes the inactive slot(s) and marks them primary.
2. Reboot. The new slot boots on trial (GRUB `_TRY=1` / Pi tryboot).
3. `roomnode-mark-good.service` waits up to 180 s for
   `http://127.0.0.1:8080/about` (roomnoded's BirdDog API). Healthy →
   `rauc status mark-good` (and the Pi backend commits). Unhealthy →
   `mark-bad` + reboot → bootloader falls back to the old slot.
4. A hang is caught by the hardware watchdog (`RuntimeWatchdogSec=30s`),
   which reboots into the old slot the same way.

Safety valve: mark-good only rolls back when the *other* slot was confirmed
before (`/var/lib/roomnode-os/update/confirmed`). On a factory-fresh device,
or a slot that was already confirmed, it always marks good, so a broken
config can never cause a reboot loop.

### Signing keys

- **Never committed.** `image/.gitignore` excludes `rauc/keys/` and `*.key.pem`.
- **Development:** `image/rauc/gen-dev-keys.sh` creates a dev CA and signing
  cert in `image/rauc/keys/dev/`. Images built with them trust only bundles
  signed by that dev CA. Don't deploy them.
- **This repository:** the secrets below are set (created 2026-12-08). Every
  CI image trusts every CI bundle, so devices update across builds. The CA
  key stays offline (the maintainer's `~/.roomnode-signing/`); it is only
  needed to issue a new signing cert.
- **Releases:** push a `v1.2.3` tag for a stable release, `v1.2.3-beta.1`
  for a beta (a GitHub prerelease). Devices list releases from the GitHub API
  and install `roomnode-<target>-<version>.raucb`.
- **CI / releases:** repository secrets `RAUC_SIGNING_CERT`,
  `RAUC_SIGNING_KEY` (PEM) and `RAUC_KEYRING` (PEM CA cert baked into
  images). Create them once, offline:

  ```sh
  # on a trusted machine; keep ca.key.pem offline
  openssl req -x509 -newkey rsa:4096 -days 7300 -nodes -keyout ca.key.pem -out ca.cert.pem \
    -subj "/O=roomnode/CN=roomnode release CA" \
    -addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign,cRLSign
  # then a signing key/cert issued by it, as in gen-dev-keys.sh
  ```

  Without the secrets (pull requests, forks) CI generates throwaway dev keys
  and names artifacts `*-devkeys*`. Tag builds fail without real keys.
- Rotating: ship an image whose keyring contains both old and new CA
  certificates, then switch signing.

## CI

- `.github/workflows/ci.yml` — every push/PR: `gofmt`, `go vet`,
  `go test -race`, `roomnoded` for linux/amd64 + linux/arm64
  (`CGO_ENABLED=0`, Go version from `go.mod`), shellcheck of `image/`, the
  tryboot simulation, and `grub-script-check` on `grub.cfg`. No secrets.
- `.github/workflows/image.yml` — tags `v*`, PRs touching `image/`, manual:
  matrix nuc (ubuntu-24.04) / pi4, pi5 (ubuntu-24.04-arm native; set
  `qemu: true` + an x86 runner to cross-build via binfmt instead), mkosi via
  `systemd/mkosi@v25.3`, then the RAUC bundle. Artifacts per target:
  `roomnode-<target>-<ver>.img.xz`, `.raucb`, `.sha256`, and for the NUC
  the installer `.iso`. Tags publish them as a GitHub release. **Needs the signing secrets above for tags.**

### Test builds

To try a change on a device without a versioned release, run the image
workflow by hand (`gh workflow run image.yml --ref main`). Its update
bundles replace the ones on the `test` prerelease, at
`https://github.com/elliotmatson/roomnode/releases/download/test/roomnode-<target>-<ver>.raucb`
(the run's summary lists the links). Install one from the device's Device
page, under **Install from a link**. Devices never offer the test build as
an update. A test build's version (e.g.
`0.1.0-beta.8.2.gabc1234`) sorts just above the release it came from and
below the next, so a device on it takes the next release as usual.

## Packages

Base (all targets): systemd, systemd-repart, NetworkManager, avahi, OpenSSH,
RAUC; display stack: greetd, sway, Xwayland, Chromium, UxPlay, GStreamer
(base/good/bad/ugly/libav/gl/pipewire), PipeWire + WirePlumber, Mesa; add-ons:
ser2net, NUT, usbip, Tailscale (from pkgs.tailscale.com). NUC: Debian
`linux-image-amd64`, microcode, Intel firmware + VA-API (non-free),
GRUB EFI. Pi: Raspberry Pi's trixie repo (`linux-image-rpi-v8` /
`linux-image-rpi-2712`, `raspi-firmware`, `rpi-eeprom`, `raspi-utils`) —
note it also overrides some Debian packages (e.g. Mesa, Chromium) with Pi-tuned
builds, as on Raspberry Pi OS.

### Third-party add-ons (downloaded on the device)

The **Beszel agent** and **Beszel hub** are baked in by `build.sh` from a
pinned upstream release (`BESZEL_VERSION`, sha256 from the release's checksums
file), with `beszel-agent.service` and `beszel-hub.service` off until their
add-ons are enabled. The hub keeps its data in `/var/lib/beszel-hub`.

Bitfocus Companion and Companion Satellite are not in the image. When one is
turned on, `roomnode-helper` downloads the release pinned in
`internal/addons/release.go` for the device's CPU (amd64 or arm64), checks
its SHA-256, unpacks it into `/var/lib/roomnode-addons/<name>/<version>`
(root-owned, on the data partition) and starts it from
`/var/lib/roomnode-addons/<name>/current`. A new pin is downloaded on the
next apply after an update. Both run from their bundled Node.js rather than
a container: they need the Stream Decks over USB, which containers make
harder. They run as dynamic users in
the `roomnode-surfaces` group, which `deploy/addons/rootfs` creates and gives
access to Stream Decks and other control surfaces. Only one of the two can
be on, because they share the Stream Decks.

**Uptime Kuma** runs in Podman (in the image, rootful, host networking):
`uptime-kuma.service`, off until its add-on is enabled, runs
`docker.io/louislam/uptime-kuma` pinned by the digest of a release's
multi-arch index (`2.5.13-slim-rootless`, SQLite only, runs as `node`). The
first start downloads the image. Podman keeps images and volumes in
`/data/containers` (`/etc/containers/storage.conf`), not under `/var`,
because the overlay storage driver can't sit on the `/var` overlay; factory
reset wipes it. To update Kuma, change the digest in the unit. Images left
behind by an old pin aren't pruned. Containers are for apps that only ship
that way and don't need the hardware; add-ons that use USB, the display or
host stats stay native.

The NDI runtime is downloaded on-device after license acceptance and never
baked in.

## What is verified

In CI (`image` workflow, run
[48102567140](https://github.com/elliotmatson/roomnode/actions/runs/48102567140)):

- mkosi v25.3 with the Fedora 43 tools tree builds the full disk image for
  each target: Debian packages install (including Tailscale on all targets and,
  on the Pi, the Raspberry Pi repo's 6.18 kernel), and `mkosi.postinst.chroot`
  succeeds. That includes the GRUB EFI image with `squash4` on the NUC and Pi
  firmware/kernel/DTB staging on the Pi.
- systemd-repart lays out every partition. `SplitArtifacts=partitions` writes
  `roomnode-<target>.root.raw` (3.0G); the NUC disk image is 6.5G sparse and
  uses about 0.8G.
- `make-bundle.sh` builds and verifies a `.raucb` for each target with the dev
  keys (NUC 788M, pi4 818M), and the workflow uploads image, bundle and checksums.
- `ci.yml`: shellcheck, `go vet`, `go test`, and `roomnoded` cross-builds pass.

On macOS:

- `go test ./...` and `go vet ./...` pass; workflows parse (`yamllint`).
- Every script passes `sh -n` / `bash -n` (`image/scripts/lint.sh`;
  shellcheck runs in CI, it was not installed locally).
- `image/scripts/test-tryboot-backend.sh`: 13 checks covering install →
  trial → commit, failed trial → fallback, mark-bad, mark-good outside a
  trial — all pass against the real backend script.
- `gen-dev-keys.sh` output: signing cert verifies against the CA, and a CMS
  signature made with it verifies with `-purpose smimesign` (what RAUC uses).
- `hook-pi.sh` rewrites a slot-A `cmdline.txt` to slot B correctly.

## Unverified assumptions

Ordered by how likely they are to bite on first boot:

1. **mkosi details** (v25.3), now settled by CI: profile directories pick up
   their own trees; matching several profiles needs one `Profiles=|name` line
   per profile (a single `Profiles=pi4 pi5` matched nothing, which is why the
   first CI run had no Raspberry Pi repo); split-artifact naming matches what
   `make-bundle.sh` globs. Still unchecked: `IMAGE_VERSION` in
   `/usr/lib/os-release` on a booted system.
2. **Package names:** all install in CI. The apt key fingerprints in
   `fetch-apt-keys.sh` matched the downloaded keys (Tailscale `2596A99E…5868`,
   Raspberry Pi `CF8A1AF5…303E`).
3. **Pi boot files:** staging works in CI. The 6.18 RPi kernels keep DTBs in
   `/usr/lib/modules/<kver>/dtb/broadcom/` (older ones in
   `/usr/lib/linux-image-<kver>/broadcom/`), and the postinst checks both.
   Unverified on hardware: `auto_initramfs=1` picking `initramfs8`/`initramfs_2712`;
   GPT with Microsoft-basic-data FAT partitions; `autoboot.txt` on p1; tryboot.
4. **GRUB:** reading kernel/initrd from the squashfs slot via `squash4`; the
   `regexp` used to find the boot disk; `save_env` on the FAT ESP; `probe --part-uuid` giving the slot's PARTUUID.
5. **initramfs-tools:** `root=/dev/disk/by-partlabel/...` with
   `rootfstype=erofs` (Pi) / `squashfs` (NUC), the local-bottom overlay script (busybox `mount` with
   overlay options, `mountpoint`), and systemd accepting the pre-mounted
   `/etc`/`/var` overlays.
6. **systemd-repart on the running system** growing the last partition of the
   boot disk (and relocating the backup GPT) while `/data` is mounted, then
   `systemd-growfs /data` online.
7. **RAUC:** hook env (`RAUC_SLOT_NAME`, `RAUC_SLOT_MOUNT_POINT` for a vfat
   slot on `slot-post-install`); `type=raw` slots for EROFS/squashfs images; custom
   backend semantics around `set-state bad` during install.
8. **Display integration:** greetd/sway/roomnoded and `roomnode-helper` units
   come from `deploy/display` via `deploy-map.txt` and are enabled in the
   image. Nothing has run on an image-built system yet.
9. Secure Boot is not supported (unsigned GRUB).
10. **USB installer:** real NUC firmware and disks. The `image-boot`
    workflow (`image/scripts/qemu-install-test.sh`) runs the whole flow in
    QEMU after each successful `image` run, three ways: the disk image on a
    stick, the ISO written to a stick, and the ISO as a file on a Ventoy
    stick (Ventoy's release, checksum pinned). OVMF boots the stick, the
    installer is driven through the QEMU monitor (disk 1, ERASE) onto a
    blank NVMe disk, the stick is unplugged, the installer restarts the VM,
    and the installed system must serve its dashboard without offering the
    installer again or failing to mount anything. The VM has 4 GB of RAM,
    the ISO's stated minimum. Screenshots of each screen and the serial
    log are kept as artifacts. Until that workflow has passed once, treat
    the flow as unverified. On hardware, still unverified: `efibootmgr` on
    real NUC firmware, and USB sticks that report themselves as fixed disks.
