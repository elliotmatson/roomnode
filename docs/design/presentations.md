# Presentations

A presentation is an ordered list of slides that a room loops: pictures,
videos, web pages and NDI sources, each shown for a set time. Admins build
presentations in the orchestrator from its media library and assign one to a
room or a profile; the device downloads what it needs and plays it from its own
disk, so it keeps playing when the orchestrator or the internet is down.

This is phase 1 of the orchestrator roadmap (library, presentations, offline
playback). Scheduling (phase 2), the phone remote and pairing codes (phase 3),
and roles and imports (phase 4) build on it.

## On the wire

The orchestrator adds a `presentation` section to the room's desired config
(`GET /api/v1/device/config`), next to the settings layers. It carries only
the presentations that room needs:

```json
"presentation": {
  "playing": "p_7f3a",
  "presentations": [{
    "id": "p_7f3a",
    "name": "Lobby",
    "slides": [
      {"type": "image", "content": "welcome.jpg", "sha256": "…", "seconds": 10},
      {"type": "video", "content": "promo.mp4",   "sha256": "…"},
      {"type": "web",   "url": "https://example.org/events", "seconds": 30},
      {"type": "ndi",   "source": "MEDIA-PC (Output 1)", "seconds": 60}
    ]
  }]
}
```

- `content` names a file in the orchestrator's content store, fetched from
  `GET /content/{name}` with the device's key and checked against `sha256`.
- A video without `seconds` plays to its end. The orchestrator sends the
  length it read as `length_ms`; when that's missing, the device reads the
  length itself when it downloads the file (`gst-discoverer-1.0`, which
  misreads some fragmented MP4s).
- Types are `image`, `video`, `web`, `ndi`, `stream` and `placeholder`.
  Anything else is skipped, so later types don't break older devices.
- A `stream` slide is a live HLS stream (`url`, usually ending in `.m3u8`).
  The presentation page plays it muted unless the slide has `"sound": true`,
  with the browser's own HLS
  playback, and takes its `fit`. Without seconds it shows for the
  presentation's seconds per picture, like a web page. When it can't play,
  the page shows black, tries again every 10 seconds and tells roomnoded
  (`POST /presentation/stream`, JSON), which lists "Can't play the stream
  from host: why" under the section's problems until the stream plays or
  two minutes pass without news.
- The section is the orchestrator's; the device dashboard shows it but
  doesn't edit it.

## On the device

`internal/presentation` keeps the section, downloads media into
`/var/lib/roomnode/presentations/` (one file per sha256), verifies it,
deletes files no presentation uses, and reports progress (`3 of 5
downloaded`, errors) as the section's status.

The display has one more source, **Presentation**. While it is selected:

- The slide on screen is a pure function of the clock: the presentation's
  total length, and the time since a fixed epoch, give the slide and how far
  into it we are. Rooms playing the same presentation stay in step, and a
  restart picks up where the loop is now. Slides whose media isn't downloaded
  yet are left out of the loop until they are.
- Pictures and videos play in a kiosk browser page (`/presentation/`) that
  shows the current slide and preloads the next, so changes between them are
  instant and can cross-fade inside the page.
- A web slide uses the Web player with the slide's URL; an NDI slide uses the
  NDI player with the slide's source. Changing player goes through the same
  path as any source switch: the old picture stays up until the new one is
  ready.
- AirPlay and the other rules still take over as they do for any source.

Nothing is downloaded and nothing plays until a presentation is assigned.

### Storage and problems

Media downloads most-needed first: what plays now, then what the schedule
plays next (in order), then what plays outside the schedule, then
presentations sent ahead of time (tagged). The orchestrator sends each
file's `size`, so the room checks its space before downloading.

The room keeps **Keep free** (default 1 GB, set on its Presentations page;
uploads to its own presentations keep the same) free on the disk. When a
file doesn't fit, media only later presentations use is deleted, least
needed first; if that isn't enough, the presentation waits and the next
pass tries again. A file whose size wasn't sent is checked once it's down,
and deleted if it left too little free.

The section's status lists `problems`: a download that failed, not enough
space for a presentation, storage below Keep free, the playing presentation
having nothing that can play, and videos skipped for want of a length.
`error` is kept for the room not being able to download at all. The
heartbeat carries the problems and `storage` (used, free, total, reserve);
the orchestrator counts problems on Rooms and lists them, with storage, on
the room's page.

## The room's own presentations

A room can also have presentations of its own, made on its dashboard
(Presentations), so a room without an orchestrator gets the same player.
They replaced the old Slides source: on update, its pictures became a
presentation named "Slides" (the default if Slides was on screen), and
"Slides" in Companion buttons, rules and the remembered source means
Presentation.

- They are kept in `local-presentations.json`; their pictures go in the same
  media folder as the orchestrator's, named by checksum, so a picture used
  twice is stored once. Pruning keeps every picture either side uses.
- The orchestrator's settings never touch them, and its presentation IDs
  can't start with `local-`.
- What plays: Play (an override) first, then the orchestrator's assignment
  and schedule, then, when the orchestrator assigns nothing, the room's own
  schedule and its "any other time" (stored as `default` in
  local-presentations.json).
- A presentation has a seconds-per-picture default, a transition (fade or
  cut) and an advance (`""` timed, `"manual"`: each slide stays until Next
  or Previous, starting at the first slide whenever it comes on; a video
  plays once and holds its last frame); a slide can be turned off.
- Scaling (`fit`) on the presentation and, overriding it, on a picture or
  video slide: `"fit"` (the default; the whole picture, with bars),
  `"fill"` (cropped to cover the screen) or `"stretch"` (distorted to cover
  it). Rooms on older software ignore it and fit.
- A placeholder slide (`type: "placeholder"`, `content`: its note) holds a
  place for a slide not made yet. Rooms skip it; filling it puts a picture
  in its place, keeping its position and whether it's off. Both editors
  set all of these.
- The room reports its own presentations to the orchestrator, so the room's
  page can Play them.
- **Export and import** (internal/presentation/bundle.go): a presentation
  moves between rooms and the orchestrator as a zip of `presentation.json`
  (`{"format": "roomnode-presentation", "version": 1, "presentation": {...}}`
  in the room format above, without its ID) and `media/<sha256><ext>` for
  each picture and video, stored uncompressed. Import checks each file
  against its checksum and the slides as the orchestrator's are checked;
  a slide it can't use (a damaged or missing file, a type this software
  doesn't know) is left out and listed. A room exports any presentation
  whose files are all downloaded, the orchestrator's included, and imports
  as one of its own, within Keep free. The orchestrator imports into
  Content, reusing a file with the same checksum. At most 4 GB of media.
- Rooms copy from each other over the same format: see
  docs/design/nearby.md.

The Presentation source is listed while the room has any presentation.

## In the orchestrator

- **Library**: the existing content store, with thumbnails, tags and the
  video length. Phase 1 accepts videos Chromium plays as they are (MP4 with
  H.264, or WebM); converting other formats needs ffmpeg in the orchestrator
  image and comes later.
- **Presentations**: name, slides in order, each slide's time.
- **Assignment**: the presentation a room or profile plays. A room's own
  choice wins over its profiles', like settings layers.

## Status

Phase 1 is built: the device side (internal/presentation, the display's
Presentation source and /presentation/ page) and the orchestrator side
(orchestrator/server/presentations.go), and the library's thumbnails, video
lengths and warnings for videos rooms can't play
(orchestrator/server/mediainfo.go). Not built: tags in the library.
Schedules and the Screens page are built; see docs/design/scheduling.md. The phone remote is proposed in docs/design/remote.md.

## Not in phase 1

Scheduling, per-slide transitions, a phone remote, pairing codes, roles,
ProPresenter or Planning Center imports. (HLS streams came later: see
`stream` above.)
