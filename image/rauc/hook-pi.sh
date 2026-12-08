#!/bin/sh
# RAUC bundle hook for Raspberry Pi targets.
#
# The boot partition image in a bundle is built for slot A (cmdline.txt says
# root-a / rauc.slot=A). After RAUC writes it into a boot slot, point that
# slot's cmdline.txt at its own rootfs.
#
# RAUC env: RAUC_SLOT_NAME (boot.0 | boot.1), RAUC_SLOT_MOUNT_POINT.
set -eu

case "${1:-}" in
  slot-post-install)
    case "$RAUC_SLOT_NAME" in
      boot.0) slot=A label=roomnode-root-a ;;
      boot.1) slot=B label=roomnode-root-b ;;
      *) exit 0 ;;
    esac
    f="$RAUC_SLOT_MOUNT_POINT/cmdline.txt"
    [ -f "$f" ] || { echo "hook: $f missing" >&2; exit 1; }
    sed -i \
      -e "s|root=/dev/disk/by-partlabel/roomnode-root-[ab]|root=/dev/disk/by-partlabel/$label|" \
      -e "s|rauc\.slot=[A-Za-z0-9]*|rauc.slot=$slot|" \
      "$f"
    grep -q "rauc.slot=$slot" "$f" || { echo "hook: failed to retarget $f" >&2; exit 1; }
    sync
    ;;
esac
