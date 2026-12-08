# Add-on support files

`rootfs/` is layered onto the image (see `image/build.sh`). For a hand
install, copy its files to the same paths, then run
`systemd-sysusers` and `udevadm control --reload-rules && udevadm trigger`.

- `usr/lib/sysusers.d/roomnode-surfaces.conf` creates the `roomnode-surfaces`
  group.
- `etc/udev/rules.d/60-roomnode-surfaces.rules` gives that group Stream Decks
  and other control surfaces.

Bitfocus Companion and Companion Satellite, which roomnode downloads when one
of them is turned on, run as dynamic users in this group
(`internal/addons/companion.go`, `satellite.go`). Without the group their
units fail to start.
