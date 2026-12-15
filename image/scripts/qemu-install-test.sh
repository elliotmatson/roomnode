#!/bin/bash
# Boot a roomnode NUC image in QEMU from a USB stick, run the installer onto
# a blank NVMe disk, and check the installed system comes up. The iso run
# lets the ISO install by itself and power off; the others use the menu and
# pull the stick.
#
#   image/scripts/qemu-install-test.sh IMAGE OUTDIR [MODE]
#
# IMAGE is roomnode-nuc-*.img.xz (or a .raw) or the installer .iso. MODE is
#   img     the disk image written to the stick (IMAGE is .img.xz/.raw)
#   iso     the ISO written to the stick, as Etcher or dd would (default
#           for an .iso)
#   ventoy  the ISO as a file on a Ventoy stick; VENTOY_DIR is an unpacked
#           ventoy-*-linux.tar.gz. Needs root (sudo) to make the stick.
# OUTDIR gets serial.log, the screenshots (NN-stage.png) and qemu.log.
# Exit 0 on success.
#
# Needs qemu-system-x86, OVMF (non-Secure-Boot firmware), mtools, socat,
# curl, jq, xz, sfdisk. Uses KVM when
# /dev/kvm is usable, else TCG (very slow).
#
# The image's kernel console is the screen only. For the test, a copy of the
# image gets "console=ttyS0" (with "quiet loglevel=3" dropped) in its
# grub.cfg: the ESP's, edited with mtools, or the ISO's, patched in place. tty1 still shows the installer and kiosk; only kernel and systemd
# messages move to the serial port. The installed system keeps the serial
# console: the disk image's ESP is copied as it is, and from the ISO the
# installer carries console=ttyS* over (grubenv EXTRA_CMDLINE). The
# installer notes each screen in the kernel log ("roomnode-installer:
# stage=..."), which is how this script follows it. Nothing else in the
# image is changed.
#
# QEMU runs with -no-reboot: when the installer restarts the computer QEMU
# exits, and the script starts it again with the same disk and firmware
# settings (so the installer's boot entry counts) and no stick.
set -euo pipefail

img=${1:?usage: $0 IMAGE OUTDIR [MODE]}
out=${2:?usage: $0 IMAGE OUTDIR [MODE]}
mode=${3:-}
if [ -z "$mode" ]; then
  case "$img" in *.iso) mode=iso ;; *) mode=img ;; esac
fi
mkdir -p "$out"
out=$(cd "$out" && pwd)
work=${WORK:-$out/work}
mkdir -p "$work"

BOOT_TIMEOUT=${BOOT_TIMEOUT:-900}
INSTALL_TIMEOUT=${INSTALL_TIMEOUT:-1200}
REBOOT_TIMEOUT=${REBOOT_TIMEOUT:-900}
HTTP_PORT=${HTTP_PORT:-8080}
# The ISO runs from memory; 4 GB is the smallest computer it supports.
MEMORY=${MEMORY:-4096}

log() { echo "[$(date +%H:%M:%S)] $*" >&2; }
sudo=
[ "$(id -u)" = 0 ] || sudo=sudo

ovmf_code=
ovmf_vars=
for d in /usr/share/OVMF /usr/share/edk2/ovmf /usr/share/qemu; do
  for c in OVMF_CODE_4M.fd OVMF_CODE.fd; do
    if [ -z "$ovmf_code" ] && [ -f "$d/$c" ]; then
      ovmf_code=$d/$c
      ovmf_vars=$d/${c/CODE/VARS}
    fi
  done
done
if [ -z "$ovmf_code" ] || [ ! -f "$ovmf_vars" ]; then
  log "OVMF firmware not found"
  exit 1
fi

stick=$work/stick.raw
case "$mode" in
img)
  # --- the stick: a copy of the disk image with a serial console --------
  log "preparing USB stick image from $img"
  case "$img" in
    *.xz) xz -dc "$img" >"$stick" ;;
    *) cp "$img" "$stick" ;;
  esac
  start=$(sfdisk -J "$stick" | jq -r '.partitiontable.partitions[] | select(.name == "roomnode-esp") | .start')
  if [ -z "$start" ] || [ "$start" = null ]; then
    log "no roomnode-esp partition in $img"
    exit 1
  fi
  esp="$stick@@$((start * 512))"
  export MTOOLS_SKIP_CHECK=1
  mcopy -n -i "$esp" ::/EFI/BOOT/grub.cfg "$work/grub.cfg"
  # The whole journal goes to the serial log too, so a failing unit's own
  # messages are there to read.
  # Each word on its own: the line also has the boot splash's words.
  sed -i -e 's/ quiet / /' -e 's/ loglevel=3 / /' -e 's/ splash / /' \
    -e 's/ console=tty1 / console=ttyS0,115200 systemd.journald.forward_to_console=1 /' "$work/grub.cfg"
  if ! grep -q 'console=ttyS0,115200 ' "$work/grub.cfg"; then
    log "could not add the serial console to grub.cfg"
    exit 1
  fi
  mcopy -o -i "$esp" "$work/grub.cfg" ::/EFI/BOOT/grub.cfg
  ;;
iso|ventoy)
  # --- the ISO with a serial console --------------------------------------
  # Patched in place, at the same length, so the ISO's layout (hybrid GPT,
  # El Torito) is untouched: rebuilding it with xorriso trips over the
  # partitions grub-mkrescue made. grub.cfg is stored once, in one piece.
  log "adding a serial console to $img"
  iso=$work/roomnode.iso
  cp "$img" "$iso"
  from=' quiet loglevel=3 console=tty1'
  to=' console=tty1 console=ttyS0   '
  [ "${#from}" = "${#to}" ] || { log "patch lengths differ"; exit 1; }
  offs=$(grep -obaF -- "$from" "$iso" | cut -d: -f1)
  if [ "$(printf '%s\n' "$offs" | grep -c .)" != 1 ]; then
    log "expected the ISO's kernel command line exactly once (found: ${offs:-none})"
    exit 1
  fi
  printf '%s' "$to" | dd of="$iso" bs=1 seek="$offs" conv=notrunc status=none
  if [ "$mode" = iso ]; then
    # Written to the stick byte for byte, as Etcher or dd would.
    cp "$iso" "$stick"
    truncate -s 8G "$stick"
  else
    # --- a Ventoy stick with the ISO on it --------------------------------
    [ -x "${VENTOY_DIR:-}/Ventoy2Disk.sh" ] || { log "VENTOY_DIR must be an unpacked ventoy-*-linux.tar.gz"; exit 1; }
    log "making a Ventoy stick"
    rm -f "$stick"
    truncate -s 8G "$stick"
    loop=$($sudo losetup -f --show -P "$stick")
    (cd "$VENTOY_DIR" && printf 'y\ny\n' | $sudo ./Ventoy2Disk.sh -I -g "$loop") >"$work/ventoy.log" 2>&1 ||
      { cat "$work/ventoy.log" >&2; $sudo losetup -d "$loop"; exit 1; }
    $sudo partprobe "$loop" 2>/dev/null || true
    sleep 2
    mkdir -p "$work/ventoy"
    $sudo mount -t exfat "${loop}p1" "$work/ventoy"
    $sudo cp "$iso" "$work/ventoy/roomnode.iso"
    $sudo mkdir -p "$work/ventoy/ventoy"
    # Pick the ISO after 5 s and skip the second menu ("Boot in normal
    # mode"), as a person would by pressing Enter twice.
    printf '%s\n' '{"control":[{"VTOY_DEFAULT_IMAGE":"/roomnode.iso"},{"VTOY_MENU_TIMEOUT":"5"},{"VTOY_SECONDARY_BOOT_MENU":"0"}]}' |
      $sudo tee "$work/ventoy/ventoy/ventoy.json" >/dev/null
    $sudo umount "$work/ventoy"
    $sudo losetup -d "$loop"
    $sudo chown "$(id -u):$(id -g)" "$stick"
  fi
  ;;
*)
  log "unknown mode $mode (img, iso or ventoy)"
  exit 2
  ;;
esac

# --- the computer -----------------------------------------------------------
qemu-img create -q -f qcow2 "$work/internal.qcow2" 16G
cp "$ovmf_vars" "$work/vars.fd"
accel=tcg
cpu=max
if [ -r /dev/kvm ] && [ -w /dev/kvm ]; then
  accel=kvm
  cpu=host
fi
mon=$work/monitor.sock
serial=$out/serial.log
: >"$serial"
qpid=
trap '[ -n "$qpid" ] && kill "$qpid" 2>/dev/null || true' EXIT

# start_qemu [stick]: start the computer, with the USB stick in or not.
start_qemu() {
  local usb=()
  if [ "${1:-}" = stick ]; then
    # shellcheck disable=SC2054 # QEMU options are comma-separated
    usb=(-drive "if=none,id=stick,format=raw,file=$stick"
      -device usb-storage,bus=xhci.0,drive=stick,id=usbstick,removable=on,bootindex=0)
  fi
  rm -f "$mon"
  log "starting QEMU ($accel, $MEMORY MB${1:+, USB stick in})"
  qemu-system-x86_64 \
    -machine "q35,accel=$accel" -cpu "$cpu" -smp 2 -m "$MEMORY" -no-reboot \
    -drive "if=pflash,format=raw,unit=0,readonly=on,file=$ovmf_code" \
    -drive "if=pflash,format=raw,unit=1,file=$work/vars.fd" \
    -device qemu-xhci,id=xhci \
    "${usb[@]}" \
    -drive "if=none,id=nvm,format=qcow2,file=$work/internal.qcow2" \
    -device nvme,serial=roomnode-test,drive=nvm,bootindex=1 \
    -netdev "user,id=n0,hostfwd=tcp:127.0.0.1:$HTTP_PORT-:80" \
    -device virtio-net-pci,netdev=n0 \
    -vga std -display none \
    -chardev "file,id=s0,path=$serial,append=on" -serial chardev:s0 \
    -monitor "unix:$mon,server,nowait" \
    >>"$out/qemu.log" 2>&1 &
  qpid=$!
  for _ in $(seq 1 50); do
    [ -S "$mon" ] && return 0
    sleep 0.2
  done
  return 1
}
start_qemu stick

monitor() { printf '%s\n' "$*" | socat - "UNIX-CONNECT:$mon" >/dev/null; }
shot_n=0
shot() {
  shot_n=$((shot_n + 1))
  local f
  f=$(printf '%s/%02d-%s.png' "$out" "$shot_n" "$1")
  monitor "screendump -f png $f" || true
  # The monitor answers before the file is written.
  for _ in 1 2 3 4 5 6 7 8 9 10; do [ -s "$f" ] && break; sleep 0.5; done
  log "screenshot $f"
}
keys() {
  local k
  for k in "$@"; do
    monitor "sendkey $k"
    sleep 0.3
  done
}

# count NAME: how many times "stage=NAME" is in the serial log.
count() { grep -c "roomnode-installer: stage=$1" "$serial" 2>/dev/null || true; }
# wait_stage NAME TIMEOUT [MIN]: until stage NAME has been seen MIN times.
wait_stage() {
  local name=$1 timeout=$2 min=${3:-1} t=0
  while [ "$(count "$name")" -lt "$min" ]; do
    if ! kill -0 "$qpid" 2>/dev/null; then
      log "QEMU exited"
      return 1
    fi
    if [ "$(count error)" -gt 0 ]; then
      log "installer reported an error"
      return 1
    fi
    if [ "$t" -ge "$timeout" ]; then
      log "timed out waiting for stage=$name"
      return 1
    fi
    sleep 5
    t=$((t + 5))
  done
  log "stage=$name"
}
fail() {
  log "FAIL: $*"
  shot failure
  exit 1
}

[ -S "$mon" ] || fail "QEMU monitor socket did not appear"

# The ISO's first boot entry installs by itself (roomnode.autoinstall) after
# a countdown. The iso run lets it: it installs and powers off, and QEMU
# exits. The other runs press Enter during the countdown (the ventoy run) or
# have no countdown (the disk image) and go through the menu.
if [ "$mode" = iso ]; then
  wait_stage countdown "$BOOT_TIMEOUT" || fail "the install countdown did not appear"
  sleep 2
  shot countdown
  wait_stage installing 60 || fail "install did not start by itself"
  sleep 20
  shot progress
  wait_stage "done" "$INSTALL_TIMEOUT" || fail "install did not finish"
  shot "done"
  wait_stage poweroff 60 || fail "installer did not power off"
  t=0
  while kill -0 "$qpid" 2>/dev/null; do
    [ "$t" -ge 180 ] && fail "the computer did not power off"
    sleep 5
    t=$((t + 5))
  done
  log "powered off; starting again without the stick"
else
  if [ "$mode" = ventoy ]; then
    wait_stage countdown "$BOOT_TIMEOUT" || fail "the install countdown did not appear"
    sleep 2
    shot countdown
    keys ret
  fi
  # 1. installer menu (the stick boots, first-boot setup runs, then the menu).
  wait_stage menu "$BOOT_TIMEOUT" || fail "installer menu did not appear"
  [ "$(count installing)" -eq 0 ] || fail "the install started before anyone chose a disk"
  sleep 2
  shot menu
  keys 1 ret
  # 2. confirm
  wait_stage confirm 60 || fail "confirm screen did not appear"
  sleep 1
  shot confirm
  keys shift-e shift-r shift-a shift-s shift-e ret
  # 3. installing
  wait_stage installing 60 || fail "install did not start"
  sleep 20
  shot progress
  wait_stage "done" "$INSTALL_TIMEOUT" || fail "install did not finish"
  sleep 2
  shot "done"
  # 4. pull the stick: the installer restarts the computer by itself, and
  # QEMU (-no-reboot) exits.
  monitor "device_del usbstick"
  log "USB stick removed"
  wait_stage restarting 60 || fail "installer did not notice the stick was removed"
  t=0
  while kill -0 "$qpid" 2>/dev/null; do
    [ "$t" -ge 180 ] && fail "the computer did not restart"
    sleep 5
    t=$((t + 5))
  done
fi
start_qemu || fail "QEMU monitor socket did not appear after the restart"
log "restarted; the internal disk is the only disk left"
menus=$(count menu)
# 5. the installed system answers. (The stick's own roomnoded also served the
# dashboard during the install, so this only counts after the restart.)
t=0
code=000
while :; do
  for p in /setup /login; do
    code=$(curl -s -o /dev/null -m 5 -w '%{http_code}' "http://127.0.0.1:$HTTP_PORT$p" || true)
    [ "$code" = 200 ] && break 2
  done
  [ "$t" -ge "$REBOOT_TIMEOUT" ] && fail "dashboard did not answer after the restart (last HTTP $code)"
  sleep 5
  t=$((t + 5))
done
log "dashboard answered (HTTP 200)"
sleep 30
shot booted
[ "$(count menu)" -eq "$menus" ] || fail "the installer was offered again on the installed system"
# Every mount must succeed on both boots: the EFI partition holds the slot
# state that updates write, so a missing /efi would only show up at the first
# update.
if grep -a "Failed to mount" "$serial" >/dev/null; then
  grep -a "Failed to mount" "$serial" | sed 's/\x1b\[[0-9;]*m//g' >&2
  fail "a filesystem failed to mount"
fi
# The kiosk (greetd -> sway) must start, and the initramfs scripts must not
# hit missing commands.
if grep -a "Failed to start greetd" "$serial" >/dev/null; then
  grep -aE "greetd|sway|start-sway" "$serial" | sed 's/\x1b\[[0-9;]*m//g' | tail -60 >&2
  fail "the kiosk (greetd) failed to start"
fi
if grep -aE "^/scripts/.*not found" "$serial" >/dev/null; then
  grep -aE "^/scripts/.*not found" "$serial" >&2
  fail "an initramfs script hit a missing command"
fi
log "PASS"
