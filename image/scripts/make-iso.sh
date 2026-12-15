#!/bin/bash
# Build the NUC installer ISO from a built NUC disk image.
#
#   image/scripts/make-iso.sh DISK.raw ROOT.raw OUT.iso [VERSION]
#
# DISK.raw is the full disk image and ROOT.raw its root partition (mkosi's
# split roomnode-nuc*.root.raw). The ISO is a hybrid: it can be written to a
# USB stick byte for byte (Etcher, dd), copied as a file
# onto a Ventoy stick, or burned to a CD. It starts on UEFI only.
#
# What's on it:
#   /EFI/BOOT/BOOTX64.EFI, efi.img   GRUB (grub-mkrescue), which finds the
#                                    ISO's files wherever the ISO is
#   /boot/grub/grub.cfg              two entries: install by itself, or ask
#   /boot/vmlinuz, /boot/initrd.img  the image's own kernel and initramfs
#   /boot/esp.cpio.gz                the boot partition and the layout
#   /boot/root.cpio                  the root squashfs, in 64 MB pieces
# GRUB loads the last two as extra initramfs pieces, so once Linux starts
# everything is in memory and the stick is no longer read; local-top/
# roomnode-live in the initramfs turns them into the running system and the
# files roomnode-installer installs from. That is what makes Ventoy work:
# Ventoy lets GRUB read the ISO, but the running Linux system can't see it.
#
# Needs grub-mkrescue with x86_64-efi modules (grub-common,
# grub-efi-amd64-bin), xorriso, mtools, cpio, unsquashfs, sfdisk, jq.
set -euo pipefail

disk=${1:?usage: $0 DISK.raw ROOT.raw OUT.iso [VERSION]}
root=${2:?usage: $0 DISK.raw ROOT.raw OUT.iso [VERSION]}
out=${3:?usage: $0 DISK.raw ROOT.raw OUT.iso [VERSION]}
version=${4:-dev}

grub_efi=${GRUB_EFI_DIR:-/usr/lib/grub/x86_64-efi}
[ -d "$grub_efi" ] || { echo "error: no GRUB x86_64-efi modules at $grub_efi (install grub-efi-amd64-bin)" >&2; exit 1; }
mkrescue=$(command -v grub-mkrescue || command -v grub2-mkrescue) ||
  { echo "error: grub-mkrescue not found (install grub-common)" >&2; exit 1; }

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
iso=$work/iso
live=$work/live/roomnode-live
mkdir -p "$iso/boot/grub" "$live"

echo "==> kernel and initramfs"
unsquashfs -q -n -d "$work/sq" "$root" usr/lib/roomnode/kernel >/dev/null
cp "$work/sq/usr/lib/roomnode/kernel/vmlinuz" "$iso/boot/vmlinuz"
cp "$work/sq/usr/lib/roomnode/kernel/initrd.img" "$iso/boot/initrd.img"

echo "==> layout and boot partition"
sfdisk --dump "$disk" >"$live/layout.sfdisk"
read -r start size < <(sfdisk -J "$disk" |
  jq -r '.partitiontable.partitions[] | select(.name == "roomnode-esp") | "\(.start) \(.size)"')
[ -n "${start:-}" ] || { echo "error: no roomnode-esp partition in $disk" >&2; exit 1; }
dd if="$disk" of="$live/esp.img" bs=512 skip="$start" count="$size" status=none

echo "==> root image"
# Just the squashfs, not the whole 3 GB partition: bytes_used is the
# little-endian 64-bit value at offset 40 of the superblock.
[ "$(head -c 4 "$root")" = hsqs ] || { echo "error: $root is not a squashfs" >&2; exit 1; }
used=$(od -An -t u8 -j 40 -N 8 --endian=little "$root" | tr -d ' ')
used=$(( (used + 4095) / 4096 * 4096 ))
head -c "$used" "$root" | split -b 64M -a 3 - "$work/live/roomnode-live/root.img."

# Two pieces: the small one gzip'd (the boot partition is mostly empty),
# the root not (squashfs is compressed already).
(cd "$work/live" && printf '%s\n' roomnode-live roomnode-live/layout.sfdisk roomnode-live/esp.img |
  cpio --quiet -o -H newc -R 0:0 | gzip -9 >"$iso/boot/esp.cpio.gz")
(cd "$work/live" && find roomnode-live -name 'root.img.*' | sort |
  cpio --quiet -o -H newc -R 0:0 >"$iso/boot/root.cpio")

cat >"$iso/boot/grub/grub.cfg" <<EOF
# roomnode installer $version: runs roomnode from memory and installs it
# on this computer's disk (roomnode-installer). The first entry needs no
# keyboard: after a countdown it installs on the computer's only disk and
# powers off (roomnode.autoinstall). With more than one disk, or roomnode
# already on it, it erases nothing. The second entry asks.
set timeout=5
set default=0
# Once, so the install test can find and edit it.
set args="root=/dev/loop0 rootfstype=squashfs ro roomnode.live systemd.gpt_auto=0 systemd.mask=efi.mount systemd.mask=systemd-repart.service systemd.mask=rauc.service quiet loglevel=3 console=tty1"

menuentry "Install roomnode $version, then power off" {
  echo "Loading roomnode into memory. This takes a minute or two..."
  linux /boot/vmlinuz \$args roomnode.autoinstall
  initrd /boot/initrd.img /boot/esp.cpio.gz /boot/root.cpio
}

menuentry "Install roomnode $version and choose the disk" {
  echo "Loading roomnode into memory. This takes a minute or two..."
  linux /boot/vmlinuz \$args
  initrd /boot/initrd.img /boot/esp.cpio.gz /boot/root.cpio
}
EOF

echo "==> $out"
rm -f "$out"
"$mkrescue" -d "$grub_efi" -o "$out" "$iso" -- -volid ROOMNODE >/dev/null 2>"$work/mkrescue.log" ||
  { cat "$work/mkrescue.log" >&2; exit 1; }
ls -lh "$out"
