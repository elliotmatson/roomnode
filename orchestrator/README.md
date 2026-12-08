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

At least one allow-list (or `ALLOW_ALL`) is required. E-mail and domain rules
ignore an address the provider marks `email_verified: false`. The flow uses the
authorization code with PKCE, a nonce, and a state value tied to the browser by
a short-lived cookie; the ID token must be RS256-signed by a key from the
provider's JWKS, with matching issuer, audience (and `azp`), and valid times.

## Using the UI

- **Rooms** (`/ui/`): every device with a status dot (online, not responding,
  offline), what it's showing, when it was last seen, groups, version and
  whether its settings are in sync. It refreshes itself every few seconds.
- **A room** (`/ui/devices/{id}`): live status (signal, resolution, AirPlay,
  addresses, version, add-ons), a screen preview, tiles to switch the source,
  identify / restart roomnode / reboot, the room's name and groups, recent
  commands, and links to each settings section. Settings sections open as
  forms built from the schema the device reports and are applied on the device
  right away (the device validates them; errors are shown on the form).
  Secrets are never sent to the browser; leave a password field empty to keep it.
- **Every room / Groups / a room's fleet settings**: the config layers pushed
  to devices (below), edited with the same forms. Each field has a "set here"
  switch; off means the layer doesn't set it. A JSON editor is there for keys
  no schema covers (secrets show as `********`; leave them to keep them).
- **Add a room**, **Content**, **Software updates**: enrollment tokens,
  hosted files, releases and rollouts.

Forms post with a per-session CSRF token and are refused from another origin.

## Admin API

`POST /api/v1/login {"password": "..."}` returns `{"token": "rna_..."}`; send it as
`Authorization: Bearer <token>` (24h). The UI keeps the same kind of token in an
`HttpOnly`, `SameSite=Lax` cookie.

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
| `GET /api/v1/groups`, `PUT/DELETE /api/v1/groups/{name}` | `{"priority": 10, "config": {...}}` |
| `GET/PUT /api/v1/global-config` | JSON object |
| `GET/POST /api/v1/content`, `DELETE /api/v1/content/{name}` | multipart field `file` (optional `name`) |
| `GET/POST /api/v1/releases` | `{"version","bundle_url","sha256","notes"}` |
| `GET/POST /api/v1/rollouts` | `{"release_id","group":"","stages":[10,50,100],"failure_threshold":0.2}` |
| `POST /api/v1/rollouts/{id}/advance`, `/halt` | move to next stage (→ `done` after the last), or stop |

Command types: `select_source` (`{"source"}`), `identify`, `restart` (restarts
roomnoded), `reboot`, `set_section` (`{"section", "values"}`; the `fleet`
section can't be changed remotely), `preview`. A device lists the ones it can
do in its status (`capabilities`).

### Config layering

The desired config for a device is a deep merge of **global < each group the
device is in (ascending `priority`, then name) < the device's own layer**.
Objects merge key by key; anything else (incl. arrays) replaces; `null` deletes
a key. The version is a hash of the merged document, so devices re-pull exactly
when their effective config changes. Content is referenced from config by its
URL (`/content/{name}`); devices fetch it with their API key.

A `set_section` command changes the device directly; if a layer also sets that
key, the device's next config sync puts the layer's value back (the settings
page warns about this).

### Rollouts

A device is in a rollout if it's in the rollout's group (or the group is empty),
isn't already on the release version, and `fnv32a("<rollout>/<device>") % 100 <
stages[stage]`. Buckets are stable, so a stage only ever adds devices. Each
device gets one attempt; once `failed / (failed + succeeded) >= failure_threshold`
the rollout halts automatically. Stages advance manually via `/advance`.

## Device API

See `internal/fleet/fleetapi/types.go`. Devices enroll with a token
(`POST /api/v1/enroll`), receive a per-device API key (stored SHA-256-hashed),
then heartbeat, pull config and report results with `Authorization: Bearer`.

Devices sit behind NAT and only call out, so remote control is a long-poll:

1. The heartbeat response lists `features` (`commands`, `schema`) and the
   `schema_hash` the orchestrator has. Older devices ignore these; older
   orchestrators don't send them and new devices then skip the calls below.
2. `GET /api/v1/device/commands?wait=25s` returns as soon as a command is
   queued (or after the wait) with `{"commands": [...], "watch": bool,
   "preview_seconds": n}`. Commands go from `queued` to `sent` here.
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
