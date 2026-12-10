#!/bin/bash
# Build a roomnode disk image for one target.
#
#   image/build.sh nuc
#
# Env:
#   VERSION        image version (default: git describe)
#   RAUC_KEYRING   CA cert(s) devices trust for bundles
#                  (default: image/rauc/keys/dev/ca.cert.pem from gen-dev-keys.sh)
#   MKOSI          mkosi binary (default: mkosi)
#   MKOSI_ARGS     extra mkosi arguments
#   NO_ISO=1       skip the NUC installer ISO
#
# Steps: cross-build roomnoded (CGO_ENABLED=0), stage it plus the RAUC
# keyring into an extra tree, layer any deploy/*/rootfs trees from other
# components, then run mkosi with the target profile. Linux only.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/.." && pwd)
target=${1:-}

case "$target" in
  nuc) goarch=amd64 ;;
  *) echo "usage: $0 nuc" >&2; exit 2 ;;
esac

VERSION=${VERSION:-$(git -C "$repo" describe --tags --always --dirty 2>/dev/null || echo dev)}
# mkosi/os-release want a plain version string.
VERSION=${VERSION#v}
MKOSI=${MKOSI:-mkosi}
stage="$here/.build/$target/extra"
rm -rf "$stage"
mkdir -p "$stage/usr/bin" "$stage/etc/rauc"

echo "==> roomnoded $VERSION linux/$goarch"
(cd "$repo" && CGO_ENABLED=0 GOOS=linux GOARCH=$goarch go build -trimpath \
  -ldflags "-s -w -X main.version=$VERSION" -o "$stage/usr/bin/roomnoded" ./cmd/roomnoded)
# Root helper that applies add-on changes for roomnoded (roomnode-helper.service).
echo "==> roomnode-helper linux/$goarch"
(cd "$repo" && CGO_ENABLED=0 GOOS=linux GOARCH=$goarch go build -trimpath \
  -ldflags "-s -w" -o "$stage/usr/bin/roomnode-helper" ./cmd/roomnode-helper)

# NDI viewer (cmd/roomnode-ndi-view): loads NDI's runtime, which roomnoded
# downloads only after the license is accepted.
echo "==> roomnode-ndi-view linux/$goarch"
(cd "$repo" && CGO_ENABLED=0 GOOS=linux GOARCH=$goarch go build -trimpath \
  -ldflags "-s -w" -o "$stage/usr/bin/roomnode-ndi-view" ./cmd/roomnode-ndi-view)

# NUC only: installs from a USB stick onto the internal disk
# (roomnode-installer.service in mkosi.conf.d/10-nuc). Pis are flashed directly.
if [ "$target" = nuc ]; then
  echo "==> roomnode-installer linux/$goarch"
  (cd "$repo" && CGO_ENABLED=0 GOOS=linux GOARCH=$goarch go build -trimpath \
    -ldflags "-s -w -X main.version=$VERSION" -o "$stage/usr/bin/roomnode-installer" ./cmd/roomnode-installer)
fi

# Third-party programs baked in at pinned releases, checked against the
# sha256 the project publishes. Downloads are cached in .build/downloads.
fetch() { # url sha256 -> prints the cached file's path
  local url=$1 sum=$2 f
  f="$here/.build/downloads/$sum-${url##*/}"
  if [ ! -s "$f" ]; then
    mkdir -p "$here/.build/downloads"
    curl -fsSL --retry 3 -o "$f.part" "$url"
    mv "$f.part" "$f"
  fi
  echo "$sum  $f" | sha256sum -c --quiet - >&2 || { rm -f "$f"; echo "error: checksum mismatch for $url" >&2; exit 1; }
  echo "$f"
}

# Beszel agent (beszel-agent.service, off until enabled from the dashboard).
BESZEL_VERSION=0.21.2
case "$goarch" in
  amd64) beszel_sum=0359a4c3b9d800ba865b2be4081c7f0df8ba29a8c5c0ac76e72f490f28496909 ;;
esac
echo "==> beszel-agent $BESZEL_VERSION linux/$goarch"
beszel_tgz=$(fetch "https://github.com/henrygd/beszel/releases/download/v$BESZEL_VERSION/beszel-agent_linux_$goarch.tar.gz" "$beszel_sum")
tar -xzf "$beszel_tgz" -C "$stage/usr/bin" beszel-agent
chmod 0755 "$stage/usr/bin/beszel-agent"

# Beszel hub (beszel-hub.service, off until enabled), same release.
case "$goarch" in
  amd64) beszel_hub_sum=7d0b8d9547e36aa05230763fed3d9b75fb5a72e37b9d813712ba1c0c21fed045 ;;
esac
echo "==> beszel hub $BESZEL_VERSION linux/$goarch"
beszel_hub_tgz=$(fetch "https://github.com/henrygd/beszel/releases/download/v$BESZEL_VERSION/beszel_linux_$goarch.tar.gz" "$beszel_hub_sum")
tar -xzf "$beszel_hub_tgz" -C "$stage/usr/bin" beszel
chmod 0755 "$stage/usr/bin/beszel"

# uxplay source for mkosi.build.chroot (see there for why it isn't Debian's).
# Pinned to an upstream commit after 1.73.7: 1.73.7 rejects every AirPlay
# code ("client_proof_len 20 invalid": it wanted a 64-byte SRP proof where
# iPhones send 20), and the fixes for that, for the pairing salt and for a
# crash after PIN pairing aren't in a release yet. Go back to a tag once
# one includes 3af5c23.
UXPLAY_REF=3af5c2367ee966968195a76e4494d4a540ec00ed
uxplay_sum=9eb9f118d68892f030db64bf7a81864c9c4ab21321697b20d71a2488d7d03fde
echo "==> uxplay ${UXPLAY_REF:0:7} source"
uxplay_tgz=$(fetch "https://github.com/FDH2/UxPlay/archive/$UXPLAY_REF.tar.gz" "$uxplay_sum")
uxplay_src="$here/.build/src/uxplay-${UXPLAY_REF:0:7}"
rm -rf "$uxplay_src"
mkdir -p "$uxplay_src"
tar -xzf "$uxplay_tgz" -C "$uxplay_src" --strip-components=1

# sway source for mkosi.build.chroot: Debian trixie's sway 1.10.1 with the
# fix for sway#8580 (opacity on a window without borders isn't drawn until
# the window draws again, so fades through black never showed; roomnode
# #1). The fix is three upstream commits from sway 1.11, in
# image/patches/sway. Drop this once the image's Debian has sway >= 1.11.
SWAY_VERSION=1.10.1
sway_sum=b2fbf3a2f94c8926efa18d6af59bb9f5f1eafa6d46491284b1610c57bef2d105
echo "==> sway $SWAY_VERSION source, patched"
sway_tgz=$(fetch "https://github.com/swaywm/sway/releases/download/$SWAY_VERSION/sway-$SWAY_VERSION.tar.gz" "$sway_sum")
sway_src="$here/.build/src/sway-$SWAY_VERSION"
rm -rf "$sway_src"
mkdir -p "$sway_src"
tar -xzf "$sway_tgz" -C "$sway_src" --strip-components=1
for p in "$here"/patches/sway/*.patch; do
  patch -d "$sway_src" -p1 --quiet <"$p"
done

keyring=${RAUC_KEYRING:-$here/rauc/keys/dev/ca.cert.pem}
if [ ! -s "$keyring" ]; then
  echo "error: no RAUC keyring at $keyring" >&2
  echo "       run image/rauc/gen-dev-keys.sh for development keys, or set RAUC_KEYRING" >&2
  exit 1
fi
install -m 0644 "$keyring" "$stage/etc/rauc/keyring.pem"

# Third-party apt repo keys (not committed).
if [ ! -s "$here/mkosi/mkosi.sandbox/etc/apt/keyrings/tailscale.gpg" ]; then
  "$here/scripts/fetch-apt-keys.sh"
fi

# deploy/display's units run /usr/local/bin/roomnoded and roomnode-helper.
mkdir -p "$stage/usr/local/bin"
ln -sf ../../bin/roomnoded "$stage/usr/local/bin/roomnoded"
ln -sf ../../bin/roomnode-helper "$stage/usr/local/bin/roomnode-helper"

# Other components' files: explicit mapping (image/deploy-map.txt) ...
while read -r src dest mode; do
  case "$src" in ""|\#*) continue ;; esac
  if [ -e "$repo/$src" ]; then
    echo "==> $src -> $dest"
    install -D -m "$mode" "$repo/$src" "$stage$dest"
  else
    echo "==> (skip, not present) $src"
  fi
done <"$here/deploy-map.txt"
# ... and whole trees shipped as deploy/<component>/rootfs/.
extra_args=(--extra-tree="$stage" --build-sources="$uxplay_src:uxplay" --build-sources="$sway_src:sway")
for tree in "$repo"/deploy/*/rootfs; do
  [ -d "$tree" ] || continue
  echo "==> layering ${tree#"$repo"/}"
  extra_args+=(--extra-tree="$tree")
done

echo "==> mkosi --profile $target ($VERSION)"
# MKOSI_AS_ROOT=1 runs mkosi as root (CI does). Built unprivileged, every
# file in the root partition ended up owned by root:root, which breaks
# group-owned files such as dbus-daemon-launch-helper (root:messagebus).
run_mkosi=("$MKOSI")
if [ "${MKOSI_AS_ROOT:-}" = 1 ] && [ "$(id -u)" != 0 ]; then
  run_mkosi=(sudo env "PATH=$PATH" "$MKOSI")
fi
# shellcheck disable=SC2086
"${run_mkosi[@]}" -C "$here/mkosi" \
  --profile="$target" \
  --image-version="$VERSION" \
  --output="roomnode-$target" \
  "${extra_args[@]}" \
  --force \
  ${MKOSI_ARGS:-} \
  build

if [ "${MKOSI_AS_ROOT:-}" = 1 ] && [ "$(id -u)" != 0 ]; then
  sudo chown -R "$(id -u):$(id -g)" "$here/mkosi/mkosi.output"
fi

# Guard against the ways the NUC root partition has gone wrong before: no
# kernel where grub.cfg loads it, no mount point for the EFI partition (repart
# leaves /boot out), no PAM config for greetd's kiosk login, and file
# ownership flattened to root.
if [ "$target" = nuc ] && command -v unsquashfs >/dev/null 2>&1; then
  root=$(ls "$here/mkosi/mkosi.output/roomnode-$target"*.root.raw 2>/dev/null | head -n1)
  if [ -n "$root" ]; then
    listing=$(unsquashfs -lln "$root")
    for f in usr/lib/roomnode/kernel/vmlinuz usr/lib/roomnode/kernel/initrd.img efi data etc/pam.d/login etc/pam.d/greetd usr/bin/grim usr/local/bin/uxplay usr/bin/roomnode-ndi-view; do
      grep -q " squashfs-root/$f\$" <<<"$listing" || { echo "error: $f missing from the root partition" >&2; exit 1; }
    done
    helper=$(grep " squashfs-root/usr/lib/dbus-1.0/dbus-daemon-launch-helper\$" <<<"$listing" || true)
    case "$helper" in
      *" 0/0 "*|"") echo "error: file ownership lost in the root partition: ${helper:-dbus-daemon-launch-helper missing}" >&2; exit 1 ;;
    esac
    echo "==> root partition checks passed"
  fi
fi

# NUC only: the installer ISO (image/scripts/make-iso.sh), for Ventoy and for
# anyone who'd rather write an ISO. NO_ISO=1 skips it.
if [ "$target" = nuc ] && [ "${NO_ISO:-}" != 1 ]; then
  outdir="$here/mkosi/mkosi.output"
  disk='' root=''
  for f in "$outdir/roomnode-$target"*.raw; do
    case "$f" in
      *.root.raw) root=${root:-$f} ;;
      *.boot.raw) ;;
      *) disk=${disk:-$f} ;;
    esac
  done
  [ -n "$disk" ] && [ -n "$root" ] || { echo "error: no disk or root image in $outdir" >&2; exit 1; }
  "$here/scripts/make-iso.sh" "$disk" "$root" "$outdir/roomnode-$target.iso" "$VERSION"
fi

echo "==> outputs in $here/mkosi/mkosi.output:"
ls -lh "$here/mkosi/mkosi.output/roomnode-$target"* 2>/dev/null || true
