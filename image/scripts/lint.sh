#!/bin/sh
# Static checks for the image pipeline: shellcheck every shell script under
# image/ and `sh -n` them. Runs in CI (image-lint job) and locally on any OS.
set -eu
cd "$(dirname "$0")/../.."

files=$(grep -rlE '^#!/bin/(ba)?sh' image | grep -v '/mkosi.output/' | sort)
status=0
for f in $files; do
  case "$(head -n1 "$f")" in
    *bash*) bash -n "$f" || status=1 ;;
    *) sh -n "$f" || status=1 ;;
  esac
done

if command -v shellcheck >/dev/null 2>&1; then
  # SC1091: sourced files (initramfs-tools /scripts/functions) only exist on target.
  # shellcheck disable=SC2086
  shellcheck -S warning -e SC1091 $files || status=1
else
  echo "lint: shellcheck not installed, syntax check only" >&2
fi

[ "$status" -eq 0 ] && echo "lint: $(echo "$files" | wc -l | tr -d ' ') scripts ok"
exit "$status"
