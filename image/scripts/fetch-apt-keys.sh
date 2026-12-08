#!/bin/sh
# Fetch the signing keys for the third-party apt repos the image uses and
# verify their fingerprints before mkosi trusts them. Keys are not committed.
#
# UNVERIFIED: the pinned fingerprints below were written from memory and must
# be checked against the vendors' published values before the first release.
# If a fingerprint mismatches, this script fails rather than trusting the key.
set -eu
here=$(cd "$(dirname "$0")/.." && pwd)

fetch() { # url dest expected-fingerprint
  url=$1 dest=$2 want=$3
  mkdir -p "$(dirname "$dest")"
  tmp=$(mktemp -d)
  curl -fsSL "$url" -o "$tmp/key"
  # Dearmor if needed, then compare the primary key fingerprint.
  if grep -q 'BEGIN PGP' "$tmp/key"; then
    gpg --batch --yes --dearmor -o "$tmp/key.gpg" "$tmp/key"
  else
    cp "$tmp/key" "$tmp/key.gpg"
  fi
  got=$(gpg --batch --with-colons --show-keys "$tmp/key.gpg" | awk -F: '/^fpr:/ {print $10; exit}')
  if [ "$got" != "$want" ]; then
    echo "fetch-apt-keys: fingerprint mismatch for $url" >&2
    echo "  want $want" >&2
    echo "  got  $got" >&2
    rm -rf "$tmp"
    exit 1
  fi
  install -m 0644 "$tmp/key.gpg" "$dest"
  rm -rf "$tmp"
  echo "fetch-apt-keys: $dest ($got)"
}

fetch https://pkgs.tailscale.com/stable/debian/trixie.noarmor.gpg \
  "$here/mkosi/mkosi.sandbox/etc/apt/keyrings/tailscale.gpg" \
  2596A99EAAB33821893C0A79458CA832957F5868

fetch https://archive.raspberrypi.com/debian/raspberrypi.gpg.key \
  "$here/mkosi/mkosi.conf.d/20-pi/mkosi.sandbox/etc/apt/keyrings/raspberrypi.gpg" \
  CF8A1AF502A2AA2D763BAE7E82B129927FA3303E
