#!/bin/sh
# Simulates a full A->B update, a failed trial and a rollback against the Pi
# tryboot RAUC backend, using temp files instead of /boot, /proc and /run.
# Runs anywhere with a POSIX shell (CI image-lint job, macOS, Linux).
set -eu
here=$(cd "$(dirname "$0")" && pwd)
backend="$here/../mkosi/mkosi.conf.d/20-pi/mkosi.extra/usr/lib/roomnode/rauc-tryboot-backend"

t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
export AUTOBOOT_DIR="$t/autoboot" STATE_DIR="$t/state" REBOOT_PARAM="$t/run/reboot-param"
export TRYBOOT_DT="$t/tryboot" CMDLINE="$t/cmdline" REQUIRE_MOUNT=0
mkdir -p "$AUTOBOOT_DIR"
cp "$here/../mkosi/mkosi.conf.d/20-pi/mkosi.extra/usr/lib/roomnode/autoboot/autoboot.txt" "$AUTOBOOT_DIR/"

fail=0
check() { # description expected actual
  if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: want '$2' got '$3'"; fail=1; fi
}
boot() { # slot tryboot(0|1)   -- simulate what the firmware would do
  echo "console=tty1 root=/dev/disk/by-partlabel/roomnode-root-x rauc.slot=$1" >"$CMDLINE"
  if [ "$2" = 1 ]; then printf '\000\000\000\001'; else printf '\000\000\000\000'; fi >"$TRYBOOT_DT"
  rm -f "$REBOOT_PARAM" # /run is a tmpfs
}
# Which slot the firmware picks for the next boot, given autoboot.txt and
# whether a tryboot reboot was requested.
firmware_pick() {
  if [ -f "$REBOOT_PARAM" ] && grep -q tryboot "$REBOOT_PARAM"; then sect=tryboot; else sect=all; fi
  p=$(awk -v want="[$sect]" '/^\[/{s=$0;next} s==want && /^boot_partition=/{sub(/.*=/,"");print;exit}' "$AUTOBOOT_DIR/autoboot.txt")
  if [ "$p" = 2 ]; then echo A; else echo B; fi
}

# Factory image: running A, committed A.
boot A 0
check "fresh: current" A "$("$backend" get-current)"
check "fresh: primary" A "$("$backend" get-primary)"
check "fresh: state B" good "$("$backend" get-state B)"

# Install to B: RAUC marks B primary.
"$backend" set-primary B
check "after install: primary" B "$("$backend" get-primary)"
check "after install: next boot" B "$(firmware_pick)"
check "after install: committed still A" A "$(REBOOT_PARAM=/nonexistent "$backend" get-primary)"

# Trial boot of B succeeds; mark-good commits it.
boot B 1
"$backend" set-state B good
check "trial ok: primary" B "$("$backend" get-primary)"
boot B 0
check "trial ok: plain reboot stays on B" B "$(firmware_pick)"

# Next update goes to A, but the trial hangs: watchdog reboot, no tryboot.
"$backend" set-primary A
check "2nd install: next boot" A "$(firmware_pick)"
boot A 1
# ... never marked good; watchdog resets (not a tryboot reboot):
rm -f "$REBOOT_PARAM"
check "failed trial: falls back" B "$(firmware_pick)"
boot B 0
"$backend" set-state A bad
check "failed trial: A bad" bad "$("$backend" get-state A)"
check "failed trial: primary" B "$("$backend" get-primary)"

# mark-good on a committed (non-trial) boot must not change anything.
"$backend" set-state B good
check "mark-good outside trial" B "$(firmware_pick)"

exit $fail
