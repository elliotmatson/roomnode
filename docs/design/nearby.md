# Nearby rooms

Rooms on the same network can copy presentations and settings from each
other, without the orchestrator. It's a pull: the room being set up asks,
and the room it copies from only ever gives. Keeping rooms in step is the
orchestrator's job; this is a one-time copy.

## Finding rooms

The image announces each room over mDNS as `_roomnode._tcp` on port 80
(avahi, `/etc/avahi/services/roomnode.service`, named by host name). The
dashboard's **Device → Nearby rooms** page browses for it
(internal/mdns), then asks each room `GET /share/api/info` for its ID, name
and whether it shares. The room's ID is random, made once, kept in
`/var/lib/roomnode/nearby.json`.

## Pairing

1. On room B, **Pair** next to room A: B sends `POST /share/api/pair/start`
   with its ID and name.
2. A makes a 6-digit code for B, valid 2 minutes, and shows it on its TV
   (the idle screen's pairing card, "Nearby rooms") and on its dashboard's
   Nearby rooms page. A new code at most every 5 seconds, so a stranger
   can't keep the screen busy.
3. Someone enters the code on B, which sends it with `POST /share/api/pair`.
   Only B can use it; five wrong codes cancel it.
4. A answers with a token (A keeps it hashed, B as is, both in nearby.json,
   mode 0600). From then on B may read A: `Authorization: Bearer <token>`.

A's **This room** switch turns pairing off (and cancels a code); rooms
already paired keep reading until **Remove**d. The token gives read access
only: there is no call that changes A.

## Copying

`GET /share/api/offer` lists A's presentations (with whether all their
files are downloaded) and its settings groups with their values.
`GET /share/api/presentations/{id}` is the presentation's export bundle
(docs/design/presentations.md); B imports it as one of its own.

Settings come in groups (internal/share/groups.go): Idle screen, Web page,
AirPlay, Screen output, Phone remote, Software update, Time zone and
Companion Satellite. B merges a group's keys into its own section and
leaves every other key alone. The idle screen's logo and background are
fetched with `GET /share/api/pictures/{key}` and saved in B's media (reused
when B has the same picture). Never shared: the room's name, AirPlay name,
PIN and password, network, logins, orchestrator enrollment, phone links,
add-on keys and tokens.

When B is enrolled, groups with any key the orchestrator's settings set on
B are shown as **Orchestrator** and can't be copied (the orchestrator would
put its value back).

## Not built

- Following a room (copying again on a schedule).
- Sending to many rooms at once (the orchestrator does that).
- Announcing a room installed without the image (no avahi service file).
