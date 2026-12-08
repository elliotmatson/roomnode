#!/bin/bash
# Build a signed RAUC update bundle from the split partition images that
# image/build.sh (mkosi SplitArtifacts=partitions) produced.
#
#   image/rauc/make-bundle.sh nuc|pi4|pi5
#
# Env:
#   VERSION       bundle version (default: git describe, must match the image)
#   RAUC_CERT     signing certificate (default: dev keys)
#   RAUC_KEY      signing key         (default: dev keys)
#   RAUC_KEYRING  CA used to verify the result (default: dev CA)
#   OUT_DIR       where to write <name>.raucb (default: mkosi.output)
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
target=${1:-}
case "$target" in
  nuc|pi4|pi5) ;;
  *) echo "usage: $0 nuc|pi4|pi5" >&2; exit 2 ;;
esac

VERSION=${VERSION:-$(git -C "$repo" describe --tags --always --dirty 2>/dev/null || echo dev)}
VERSION=${VERSION#v}
dev="$here/keys/dev"
RAUC_CERT=${RAUC_CERT:-$dev/signing.cert.pem}
RAUC_KEY=${RAUC_KEY:-$dev/signing.key.pem}
RAUC_KEYRING=${RAUC_KEYRING:-$dev/ca.cert.pem}
outputs="$here/../mkosi/mkosi.output"
OUT_DIR=${OUT_DIR:-$outputs}

find_split() { # partition SplitName
  local f
  f=$(compgen -G "$outputs/roomnode-$target*.$1.raw" | head -n1 || true)
  [ -n "$f" ] || { echo "error: no roomnode-$target*.$1.raw in $outputs (run image/build.sh $target)" >&2; exit 1; }
  echo "$f"
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
dir="$work/bundle"
mkdir -p "$dir"

# Hard links avoid copying multi-GB images (same filesystem as mktemp may
# not hold; fall back to copy).
root_img=$(find_split root)
ln "$root_img" "$dir/rootfs.img" 2>/dev/null || cp "$root_img" "$dir/rootfs.img"

{
  echo "[update]"
  echo "compatible=roomnode-$target"
  echo "version=$VERSION"
  echo "build=$(date -u +%Y%m%d%H%M%S)"
  echo
  echo "[bundle]"
  echo "format=verity"
  echo
} >"$dir/manifest.raucm"

case "$target" in
  pi4|pi5)
    boot_img=$(find_split boot)
    ln "$boot_img" "$dir/boot.vfat" 2>/dev/null || cp "$boot_img" "$dir/boot.vfat"
    install -m 0755 "$here/hook-pi.sh" "$dir/hook.sh"
    cat >>"$dir/manifest.raucm" <<'EOF'
[hooks]
filename=hook.sh

[image.boot]
filename=boot.vfat
hooks=post-install

EOF
    ;;
esac

cat >>"$dir/manifest.raucm" <<'EOF'
[image.rootfs]
filename=rootfs.img
EOF

echo "==> manifest"
cat "$dir/manifest.raucm"

mkdir -p "$OUT_DIR"
out="$OUT_DIR/roomnode-$target-$VERSION.raucb"
rm -f "$out"
rauc bundle --cert="$RAUC_CERT" --key="$RAUC_KEY" --keyring="$RAUC_KEYRING" "$dir" "$out"
rauc info --keyring="$RAUC_KEYRING" "$out"
echo "==> $out"
