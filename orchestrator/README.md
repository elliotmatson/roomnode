# roomnode orchestrator

Fleet manager for roomnode devices: inventory, enrollment, layered config push,
content hosting and staged RAUC rollouts. One static Go binary with SQLite
(pure-Go `modernc.org/sqlite`, no cgo) and a minimal server-rendered admin UI.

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
| `ROOMNODE_ADMIN_PASSWORD` or `ROOMNODE_ADMIN_PASSWORD_FILE` | — | required |
| `ROOMNODE_TLS_CERT`, `ROOMNODE_TLS_KEY` | — | serve HTTPS directly; otherwise HTTP (use a TLS proxy) |
| `-poll-seconds` | 30 | heartbeat interval suggested to devices |

## Admin API

`POST /api/v1/login {"password": "..."}` returns `{"token": "rna_..."}`; send it as
`Authorization: Bearer <token>` (24h). The UI uses the same token as a cookie.

| Method & path | Body / notes |
| --- | --- |
| `GET /healthz` | unauthenticated |
| `GET /api/v1/devices`, `GET /api/v1/devices/{id}` | inventory incl. desired vs applied config version |
| `PATCH /api/v1/devices/{id}` | `{"groups": ["lobby"], "config": {...device layer...}}` |
| `DELETE /api/v1/devices/{id}` | revokes the device credential |
| `GET/POST /api/v1/enrollment-tokens` | `{"label","reusable":false,"groups":[],"expires_in":"72h"}`; plaintext token returned once |
| `GET /api/v1/groups`, `PUT/DELETE /api/v1/groups/{name}` | `{"priority": 10, "config": {...}}` |
| `GET/PUT /api/v1/global-config` | JSON object |
| `GET/POST /api/v1/content`, `DELETE /api/v1/content/{name}` | multipart field `file` (optional `name`) |
| `GET/POST /api/v1/releases` | `{"version","bundle_url","sha256","notes"}` |
| `GET/POST /api/v1/rollouts` | `{"release_id","group":"","stages":[10,50,100],"failure_threshold":0.2}` |
| `POST /api/v1/rollouts/{id}/advance`, `/halt` | move to next stage (→ `done` after the last), or stop |

### Config layering

The desired config for a device is a deep merge of **global < each group the
device is in (ascending `priority`, then name) < the device's own layer**.
Objects merge key by key; anything else (incl. arrays) replaces; `null` deletes
a key. The version is a hash of the merged document, so devices re-pull exactly
when their effective config changes. Content is referenced from config by its
URL (`/content/{name}`); devices fetch it with their API key.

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

## Not done yet

- Auto-advancing stages, bundle SHA-256 verification on the device (RAUC verifies signatures), multiple admin users, audit log.
- UI is read-mostly: create enrollment tokens and upload content there; use the API for groups, config, releases and rollouts.
- CSRF relies on `SameSite=Strict` cookies; no rate limiting on login.
