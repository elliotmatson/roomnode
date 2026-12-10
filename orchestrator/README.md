# roomnode orchestrator

Fleet manager for roomnode devices: inventory, enrollment, remote control,
layered config push, content hosting and staged RAUC rollouts. One static Go
binary with SQLite (pure-Go `modernc.org/sqlite`, no cgo) and a server-rendered
admin UI that uses the same stylesheet as the device dashboard.

## Run

```sh
# Locally
ROOMNODE_ADMIN_PASSWORD=change-me go run ./orchestrator/cmd/roomnode-orchestrator -data ./data
open http://localhost:8443/ui/

# Docker (from orchestrator/)
echo 'change-me' > admin_password.txt && chmod 644 admin_password.txt
docker compose up -d --build
```

| Env / flag | Default | |
| --- | --- | --- |
| `ROOMNODE_LISTEN` / `-listen` | `:8443` | listen address |
| `ROOMNODE_DATA` / `-data` | `./data` (`/data` in Docker) | `orchestrator.db` + `content/` |
| `ROOMNODE_PUBLIC_URL` / `-public-url` | — | how admins reach the UI, e.g. `https://roomnode.example.ts.net`. Sets the sign-in callback, and when it is `https://` session cookies are `Secure` even if TLS ends at a proxy in front |
| `ROOMNODE_ADMIN_PASSWORD` or `ROOMNODE_ADMIN_PASSWORD_FILE` | — | admin password. Required unless single sign-on is set; with SSO it stays as a break-glass login (leave it unset to turn password login off) |
| `ROOMNODE_TLS_CERT`, `ROOMNODE_TLS_KEY` | — | serve HTTPS directly; otherwise HTTP (use a TLS proxy) |
| `-poll-seconds` | 30 | heartbeat interval suggested to devices |
| `ROOMNODE_TRUSTED_PROXIES` | loopback + private ranges | comma-separated CIDRs/addresses of proxies whose `X-Forwarded-For` names the real client (used for sign-in throttling and logs); `none` trusts nobody. The default covers a proxy on the same host or Docker network but not Tailscale's 100.64/10. Anyone who can reach the port directly from a trusted range can claim any client address, which is why the compose file publishes 8443 on 127.0.0.1 only |

Wrong passwords slow sign-in down for that client (three free tries, then a
delay that doubles up to a minute) rather than locking everyone out.

### Single sign-on (OpenID Connect)

Set `ROOMNODE_OIDC_ISSUER` to turn it on. Register the orchestrator with your
identity provider (Google Workspace, Microsoft Entra, Authentik, Keycloak,
Pocket ID, ...) as a confidential web client with the redirect URL
`<ROOMNODE_PUBLIC_URL>/ui/auth/callback`.

| Env | |
| --- | --- |
| `ROOMNODE_OIDC_ISSUER` | issuer URL, e.g. `https://accounts.google.com` (discovery is read from `/.well-known/openid-configuration`) |
| `ROOMNODE_OIDC_CLIENT_ID` | client ID |
| `ROOMNODE_OIDC_CLIENT_SECRET` or `ROOMNODE_OIDC_CLIENT_SECRET_FILE` | client secret (sent with HTTP Basic auth); leave unset for a public client |
| `ROOMNODE_OIDC_REDIRECT_URL` | default `ROOMNODE_PUBLIC_URL` + `/ui/auth/callback` |
| `ROOMNODE_OIDC_ALLOWED_EMAILS` | comma-separated addresses allowed in |
| `ROOMNODE_OIDC_ALLOWED_DOMAINS` | comma-separated e-mail domains allowed in, e.g. `example.org` |
| `ROOMNODE_OIDC_ALLOWED_GROUPS` | comma-separated groups allowed in, read from the groups claim |
| `ROOMNODE_OIDC_GROUPS_CLAIM` | claim holding the groups (default `groups`) |
| `ROOMNODE_OIDC_ALLOW_ALL` | `true` lets in anyone the provider authenticates; only for a provider that serves just your people |
| `ROOMNODE_OIDC_PROVIDER_NAME` | button text, "Sign in with ..." |
| `ROOMNODE_OIDC_SCOPES` | default `openid email profile` |

| `ROOMNODE_OIDC_SKIP_EMAIL_VERIFIED` | `true` lets e-mail and domain rules match when the provider sends no `email_verified` claim at all (e.g. Entra ID); an explicit `false` is still refused |

At least one allow-list (or `ALLOW_ALL`) is required. E-mail and domain rules
only match an address the provider marks `email_verified: true` (or `"true"`).
Admins are recorded with the provider's `sub` as well as their address. The
flow uses the authorization code with PKCE, a nonce, and a state value kept in
a signed, 10-minute cookie (nothing is held on the server, so many abandoned
sign-ins can't crowd out real ones); the ID token must be RS256-signed by a key
from the provider's JWKS, with matching issuer, audience (and `azp`), and
valid times.

## Using the UI

- **Rooms** (`/ui/`): every device with a status dot (online, not responding,
  offline), what it's showing, when it was last seen, tags, version and
  whether its settings are in sync. It refreshes itself every few seconds.
- **A room** (`/ui/devices/{id}`): live status (signal, resolution, AirPlay,
  addresses, version, add-ons), a screen preview, tiles to switch the source,
  identify / restart roomnode / reboot, the room's name and tags, the profiles
  it gets, recent
  commands, and links to each settings section. Settings sections open as
  forms built from the schema the device reports and are applied on the device
  right away (the device validates them; errors are shown on the form).
  Secrets are never sent to the browser; leave a password field empty to keep it.
- **Tags** (`/ui/tags`): labels on rooms ("groups" in the API), with the
  rooms and profiles using each.
- **Profiles** (`/ui/profiles`): named settings layers for the rooms with
  their tags or chosen rooms, in order (higher wins).
- **Every room / Profiles / a room's fleet settings**: the config layers
  pushed to devices (below), edited with the same forms. Each field has a "Set
  for every room / this profile / this room" tick box; unticked means the layer
  doesn't set it (and its control is disabled). "Advanced: edit as text
  (JSON)" is there for keys no form covers (secrets show as `********`; leave
  them to keep them).

All settings forms use the device dashboard's renderer (`internal/ui`), so
lists, tables, check lists and named choices look the same in both places. A
field of a type this orchestrator doesn't know is left out of the form and is
never sent; change it on the room or in the text editor.
- **Add a room**, **Content**, **Software updates**: enrollment tokens,
  hosted files, releases and rollouts.

Forms post with a per-session CSRF token and are refused from another origin.
**Sign out everywhere** (in the header) ends every admin session and API token
at once.

## Admin API

`POST /api/v1/login {"password": "..."}` returns `{"token": "rna_..."}`; send it as
`Authorization: Bearer <token>` (24h). The UI keeps the same kind of token in an
`HttpOnly`, `SameSite=Lax` cookie. When the API is called with that cookie
instead of a Bearer token, every request other than GET must come from the
same origin and carry the page's `X-CSRF-Token`. Request bodies must be
`Content-Type: application/json` (415 otherwise) and at most 4 MiB (413).

| Method & path | Body / notes |
| --- | --- |
| `GET /healthz` | unauthenticated |
| `GET /api/v1/devices`, `GET /api/v1/devices/{id}` | inventory incl. desired vs applied config version; `live` while the device holds the command channel |
| `PATCH /api/v1/devices/{id}` | `{"label": "Hall", "groups": ["lobby"], "config": {...device layer...}}` |
| `DELETE /api/v1/devices/{id}` | revokes the device credential |
| `POST /api/v1/devices/{id}/commands[?wait=10s]` | `{"type": "select_source", "args": {"source": "HDMI 1"}}`; with `wait`, answers once the device has acknowledged (or the wait ends) |
| `GET /api/v1/devices/{id}/commands`, `/commands/{cid}[?wait=]` | command history / one command |
| `GET /api/v1/devices/{id}/schema` | the settings sections the device reported (secrets masked) |
| `GET /api/v1/devices/{id}/preview` | latest screen preview (JPEG/PNG); asks the device to keep sending them for a while |
| `GET/POST /api/v1/enrollment-tokens` | `{"label","reusable":false,"groups":[],"expires_in":"72h"}`; plaintext token returned once |
| `DELETE /api/v1/enrollment-tokens/{id}` | revoke a joining code (rooms that already joined keep working) |
| `POST /api/v1/sessions/revoke-all` | sign out everywhere: ends every admin session and token, including this one |
| `GET /api/v1/tags` | every tag: `[{"name","rooms","profiles"}]`; a device's tags are its `groups` |
| `GET /api/v1/profiles`, `PUT/DELETE /api/v1/profiles/{id}` | `{"name","position":1,"tags":[],"rooms":[device ids],"config":{...}}`; position 1 is the top and wins; leave it out to keep the place (new: bottom) |
| `/api/v1/groups` | removed (410); group settings became profiles |
| `GET/PUT /api/v1/global-config` | JSON object |
| `GET/POST /api/v1/content`, `DELETE /api/v1/content/{name}` | multipart field `file` (optional `name`) |
| `GET/POST /api/v1/releases` | `{"version","bundle_url","sha256","notes"}`; `bundle_url` must be `https://` |
| `GET/POST /api/v1/rollouts` | `{"release_id","group":"","stages":[10,50,100],"failure_threshold":0.2}` |
| `POST /api/v1/rollouts/{id}/advance`, `/halt` | move to next stage (→ `done` after the last), or stop |

Command types: `select_source` (`{"source"}`), `identify`, `restart` (restarts
roomnoded), `reboot`, `set_section` (`{"section", "values"}`; the `fleet`
section can't be changed remotely), `preview`. A device lists the ones it can
do in its status (`capabilities`).

### Config layering

The desired config for a device is a deep merge of **global < each profile for
the device (one of its tags, or the device itself; lowest in the list first, so
higher wins) < the device's own layer**. The orchestrator then replaces the
`presentation` section's choice with the presentation itself (see
docs/design/presentations.md).
Objects merge key by key; anything else (incl. arrays) replaces; `null` deletes
a key. The version is a hash of the merged document, so devices re-pull exactly
when their effective config changes. Content is referenced from config by its
URL (`/content/{name}`); devices fetch it with their API key.

A `set_section` command changes the device directly; if a layer also sets that
key, the device's next config sync puts the layer's value back (the settings
page warns about this).

### Rollouts

A device is in a rollout if it has the rollout's tag (`group`; empty for all),
isn't already on the release version, and `fnv32a("<rollout>/<device>") % 100 <
stages[stage]`. Buckets are stable, so a stage only ever adds devices. Each
device gets one attempt; once `failed / (failed + succeeded) >= failure_threshold`
the rollout halts automatically. Stages advance manually via `/advance`.

The running version is the heartbeat's `os_version` (else `version`). A device
whose heartbeat reports the release version counts as succeeded even if its
result report was lost. A device that doesn't list the `os_update` capability
(not an image install) is marked `skipped` ("can't update") and doesn't count
towards the failure threshold. `update/result` only changes a pending row for
that rollout and device (409 otherwise).

## Device API

See `internal/fleet/fleetapi/types.go`. Devices enroll with a token
(`POST /api/v1/enroll`), receive a per-device API key (stored SHA-256-hashed),
then heartbeat, pull config and report results with `Authorization: Bearer`.

Enrollment is one transaction. A device may send a random `nonce` (16–200
characters) with its enroll request and keep it until it has enrolled: if the
reply was lost, repeating the same request within an hour returns the same
device with a fresh key instead of burning a single-use token. The heartbeat
`status` is stored up to 64 KiB and a reported schema up to 1 MiB (413 above).

Hosted content (`/content/{name}`) is served with `X-Content-Type-Options:
nosniff`, `Content-Security-Policy: sandbox; default-src 'none'`, and as an
attachment unless it is an image, video or audio file.

Devices sit behind NAT and only call out, so remote control is a long-poll:

1. The heartbeat response lists `features` (`commands`, `schema`) and the
   `schema_hash` the orchestrator has. Older devices ignore these; older
   orchestrators don't send them and new devices then skip the calls below.
2. `GET /api/v1/device/commands?wait=25s` returns as soon as a command is
   queued (or after the wait) with `{"commands": [...], "watch": bool,
   "preview_seconds": n}`. Commands go from `queued` to `sending` here, and to
   `sent` only once the reply has been written; if writing fails they go back
   to `queued` for the next poll.
3. The device runs each one and reports `POST /api/v1/device/commands/{id}/result`
   `{"ok": true, "message": "..."}` or `{"ok": false, "error": "..."}`, then
   polls again. Restart and reboot are acknowledged before they happen.
   Unanswered commands expire (queued 2 min, sent 4 min).
4. When the reported settings change (hash differs), the device sends
   `POST /api/v1/device/schema` `{"hash", "sections": [{"name", "title",
   "group", "fields", "values"}]}` with secrets masked.
5. While someone has the room's page open, polls carry `watch: true` and the
   device `PUT`s a JPEG/PNG (≤ 2 MiB) to `/api/v1/device/preview` every
   `preview_seconds`. Previews are kept in memory only.

## Database

SQLite, upgraded in place on start (`PRAGMA user_version`): existing devices,
tokens and sessions keep working.

## Not done yet

- Auto-advancing stages, bundle SHA-256 verification on the device (RAUC verifies signatures), per-user roles, audit log.
- Identify and the screen preview need device support (`fleet.Options.Identify`, `.Snapshot`); until then those controls are greyed out.
