#!/bin/sh
# Prototype display switcher for roomnoded (see internal/display).
# Each source kind has its own sway workspace; the player for that kind
# runs there. Install as /usr/lib/roomnode/switch.
#
#   switch show     (ROOMNODE_SOURCE, ROOMNODE_KIND, ROOMNODE_TARGET set)
#   switch restart
set -eu

SWAYSOCK="${SWAYSOCK:-$(ls /run/user/*/sway-ipc.*.sock 2>/dev/null | head -n1)}"
export SWAYSOCK

case "${1:-}" in
  show)
    case "$ROOMNODE_KIND" in
      idle)    ws=1 ;;
      airplay) ws=2 ;;
      ndi)     ws=3
               # Tell the NDI player which source to receive.
               printf '%s\n' "$ROOMNODE_TARGET" > /run/roomnode/ndi-source
               systemctl restart roomnode-ndi.service ;;
      web)     ws=4 ;;
      slides)  ws=5 ;;
      *) echo "unknown kind: $ROOMNODE_KIND" >&2; exit 1 ;;
    esac
    swaymsg -q workspace "$ws"
    ;;
  restart)
    systemctl restart roomnode-display.service
    ;;
  *)
    echo "usage: $0 show|restart" >&2; exit 2 ;;
esac
