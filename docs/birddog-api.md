# BirdDog API compatibility

roomnode implements the calls that the Bitfocus Companion module
[`companion-module-birddog-converters`](https://github.com/bitfocus/companion-module-birddog-converters)
makes, taken from its source (`index.js`, `actions.js`). roomnode reports
itself as a **PLAY** (decode-only), so the module never asks for
`/operationmode`.

| Call | Module uses it for | roomnode |
| --- | --- | --- |
| `GET :8080/about` | Connection check (needs `HostName`) | `HostName`, `Format: "PLAY"`, firmware, `Status: "Active"`, `NetworkConfigMethod: "DHCP"`, live `IPAddress` and `MacAddress` |
| `GET :8080/List` | Source dropdown (object keys) | NDI sources + `AirPlay`, `Web`, `Idle`, and `Presentation` when the room has one (`Slides` is still accepted by `connectTo`) |
| `GET :8080/connectTo` | Current source | `{"sourceName": ...}` |
| `POST :8080/connectTo` | Switch source | Body `{"sourceName": ...}` → `{"sourceName": ...}` (the new source, so the module updates `decode_source` and its feedback straight away) |
| `GET :8080/refresh` | Rescan sources | Runs the refresh hook |
| `GET :8080/reboot` | Reboot | `systemctl reboot` |
| `GET :8080/restart` | Restart video | Restarts the display stack |
| `ws://:6790/` | Live variables/feedback | Pushes `vid_str_name`, `src_stat`, `vid_res`, `vid_fr`, `vid_disp` |

Failures return `{"success": false, "error": "..."}`, which the module logs as a
warning.

Not implemented yet: the rest of API 2.0 (`/hostname`, `/version`,
`/decodesetup`, `/decodestatus`, `/decodeTransport`, NDI finder settings).
