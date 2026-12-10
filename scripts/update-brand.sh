#!/bin/sh
# Copies the shared design system's device-UI files from a Mesquite Labs
# brand kit release into internal/ui/static/brand/. roomnode uses the
# design system (tokens, fonts, interface icons), not the Mesquite Labs
# logo, so no logo files are copied.
#
#   scripts/update-brand.sh [tag]     # default: the tag in internal/ui/static/brand/VERSION
#
# Needs gh with access to mesquite-labs/brand. Commit the result.
set -eu
cd "$(dirname "$0")/.."
dest=internal/ui/static/brand
tag=${1:-$(cat "$dest/VERSION")}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
gh release download "$tag" --repo mesquite-labs/brand -p MesquiteLabs-Brand-Kit.zip -D "$tmp"
unzip -q "$tmp/MesquiteLabs-Brand-Kit.zip" -d "$tmp"
kit="$tmp/MesquiteLabs-Brand-Kit"
mkdir -p "$dest"
cp "$kit/12_Embedded/device-tokens.css" "$kit/12_Embedded/slider.css" "$kit/10_Icons/UI/ui-icons-sprite.svg" "$dest/"
for f in fonts.css Archivo-Regular.woff2 Archivo-SemiBold.woff2 Archivo-Bold.woff2 \
	MesquiteMono-Regular.woff2 MesquiteMono-Medium.woff2 Archivo-OFL.txt IBMPlexMono-OFL.txt MesquiteMono-OFL.txt; do
	cp "$kit/05_Fonts/WOFF2/$f" "$dest/"
done
echo "$tag" >"$dest/VERSION"
echo "brand files from $tag in $dest"
