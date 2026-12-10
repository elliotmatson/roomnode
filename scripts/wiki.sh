#!/usr/bin/env bash
# Builds the GitHub wiki from docs/guide: one page per guide, with links
# between guides pointing at wiki pages. The wiki is only a copy; edit the
# guides in docs/guide.
#
#   scripts/wiki.sh <wiki checkout>
set -euo pipefail

out=${1:?usage: scripts/wiki.sh <wiki checkout>}
src=$(cd "$(dirname "$0")/../docs/guide" && pwd)

# guide file:wiki page:sidebar title, in reading order
pages=(
  "README.md:Home:Home"
  "install-nuc.md:Install-on-an-Intel-NUC:Install on an Intel NUC"
  "first-setup.md:First-setup:First setup"
  "add-ons.md:Add-ons:Add-ons"
  "fleet.md:The-orchestrator:The orchestrator"
  "troubleshooting.md:Troubleshooting:Troubleshooting"
)

links=()
for p in "${pages[@]}"; do
  IFS=: read -r f page _ <<<"$p"
  links+=(-e "s#](${f}\([#)]\)#](${page}\1#g")
done

for p in "${pages[@]}"; do
  IFS=: read -r f page _ <<<"$p"
  # The wiki shows the page name as its title, so the guide's own heading
  # goes (except on Home, whose name says nothing).
  if [ "$page" = Home ]; then
    sed "${links[@]}" "$src/$f"
  else
    sed '1{/^# /d;}' "$src/$f" | sed '1{/^$/d;}' | sed "${links[@]}"
  fi >"$out/$page.md"
done

{
  echo "**[Home](Home)**"
  echo
  for p in "${pages[@]:1}"; do
    IFS=: read -r _ page title <<<"$p"
    echo "- [$title]($page)"
  done
} >"$out/_Sidebar.md"

echo "These pages are copied from [docs/guide](https://github.com/elliotmatson/roomnode/tree/main/docs/guide) on every change; edit them there." >"$out/_Footer.md"
