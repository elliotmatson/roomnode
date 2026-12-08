#!/bin/bash
# Boot a roomnode NUC image in QEMU as a USB stick, run the installer onto a
# blank NVMe disk, pull the stick, and check the installed system comes up.
#
#   image/scripts/qemu-install-test.sh IMAGE OUTDIR
#
# IMAGE is roomnode-nuc-*.img.xz or a .raw. OUTDIR gets serial.log, the
# screenshots (NN-stage.png) and qemu.log. Exit 0 on success.
#
# Needs qemu-system-x86, OVMF (non-Secure-Boot firmware), mtools, socat,
# curl, jq, xz, sfdisk. Uses KVM when /dev/kvm is usable, else TCG (very
# slow).
#
# The image's kernel console is the screen only. For the test, a copy of the
# image gets "console=ttyS0" (with "quiet loglevel=3 console=tty1" dropped)
# in the ESP's grub.cfg, edited with mtools without mounting anything. tty1
# still shows the installer and kiosk; only kernel and systemd messages move
# to the serial port. The installer copies the ESP, so the installed system
# keeps the serial console too. The installer notes each screen in the
# kernel log ("roomnode-installer: stage=..."), which is how this script
# follows it. Nothing else in the image is changed.
set -euo pipefail

img=${1:?usage: $0 IMAGE OUTDIR}
out=${2:?usage: $0 IMAGE OUTDIR}
mkdir -p "$out"
out=$(cd "$out" && pwd)
work=${WORK:-$out/work}
mkdir -p "$work"

BOOT_TIMEOUT=${BOOT_TIMEOUT:-900}
INSTALL_TIMEOUT=${INSTALL_TIMEOUT:-1200}
REBOOT_TIMEOUT=${REBOOT_TIMEOUT:-900}
HTTP_PORT=${HTTP_PORT:-8080}

log() { echo "[$(date +%H:%M:%S)] $*" >&2; }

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

# --- the stick: a copy of the image with a serial console ---------------
stick=$work/stick.raw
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
sed -i 's/ quiet loglevel=3 console=tty1"/ console=ttyS0,115200"/' "$work/grub.cfg"
if ! grep -q 'console=ttyS0,115200"' "$work/grub.cfg"; then
  log "could not add the serial console to grub.cfg"
  exit 1
fi
mcopy -o -i "$esp" "$work/grub.cfg" ::/EFI/BOOT/grub.cfg

# --- the computer -----------------------------------------------------------
qemu-img create -q -f qcow2 "$work/internal.qcow2" 16G
cp "$ovmf_vars" "$work/vars.fd"
accel=tcg
cpu=max
if [ -r /dev/kvm ] && [ -w /dev/kvm ]; then
  accel=kvm
  cpu=host
fi
log "starting QEMU ($accel)"
mon=$work/monitor.sock
serial=$out/serial.log
: >"$serial"
qemu-system-x86_64 \
  -machine "q35,accel=$accel" -cpu "$cpu" -smp 2 -m 4096 \
  -drive "if=pflash,format=raw,unit=0,readonly=on,file=$ovmf_code" \
  -drive "if=pflash,format=raw,unit=1,file=$work/vars.fd" \
  -device qemu-xhci,id=xhci \
  -drive "if=none,id=stick,format=raw,file=$stick" \
  -device usb-storage,bus=xhci.0,drive=stick,id=usbstick,removable=on,bootindex=0 \
  -drive "if=none,id=nvm,format=qcow2,file=$work/internal.qcow2" \
  -device nvme,serial=roomnode-test,drive=nvm,bootindex=1 \
  -netdev "user,id=n0,hostfwd=tcp:127.0.0.1:$HTTP_PORT-:80" \
  -device virtio-net-pci,netdev=n0 \
  -vga std -display none \
  -serial "file:$serial" \
  -monitor "unix:$mon,server,nowait" \
  >"$out/qemu.log" 2>&1 &
qpid=$!
trap 'kill "$qpid" 2>/dev/null || true' EXIT

monitor() { printf '%s\n' "$*" | socat - "UNIX-CONNECT:$mon" >/dev/null; }
shot_n=0
shot() {
  shot_n=$((shot_n + 1))
  local f
  f=$(printf '%s/%02d-%s.png' "$out" "$shot_n" "$1")
  monitor "screendump -f png $f" || true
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

for _ in $(seq 1 50); do
  [ -S "$mon" ] && break
  sleep 0.2
done
[ -S "$mon" ] || fail "QEMU monitor socket did not appear"

# 1. installer menu (the stick boots, first-boot setup runs, then the menu).
wait_stage menu "$BOOT_TIMEOUT" || fail "installer menu did not appear"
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
# 4. pull the stick: the installer restarts the computer by itself.
boots=$(grep -c 'Linux version' "$serial" || true)
monitor "device_del usbstick"
log "USB stick removed"
wait_stage restarting 60 || fail "installer did not notice the stick was removed"
t=0
while [ "$(grep -c 'Linux version' "$serial" || true)" -le "$boots" ]; do
  [ "$t" -ge 180 ] && fail "the computer did not restart"
  sleep 5
  t=$((t + 5))
done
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
log "PASS"
