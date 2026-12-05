# Changelog

## 0.5.0

**No ffmpeg, no RTSP: the video is made in your browser.** (0.4.4 and 0.4.5
were never published; their changes are part of this release.)

- **The video is made in the browser.** When a print ends, its frames are
  kept, and the Timelapse tab offers **Make video**: the browser reads the
  frames, encodes them with its own video encoder (WebCodecs; H.264, or VP9
  where a browser has no H.264 encoder) and writes the MP4 itself. The server
  decodes and encodes no video and runs no other program, so **ffmpeg is no
  longer needed**. It works in current Chrome, Edge, Safari and Firefox, and
  in PrusaSlicer 3's built-in browser.
- **Keeping the video needs the administrator's approval.** A person who may
  operate the printer keeps the video on the server with
  `PUT /timelapses/{id}/video`, a staged route: the administrator approves it
  at install ("Keep the timelapse video a browser made", up to 256 MiB) and
  the server writes the body to disk. The video is kept only if it reads as
  the MP4 the tab writes (one H.264 or VP9 video track, no more pictures than
  the recording has frames, every picture inside the media data; nothing is
  decoded), and only up to 1 MiB and 512 KiB a frame. Without the approval,
  or when keeping fails for any reason, the tab downloads the video instead.
  Someone who may only watch the printer gets it as a download too; a video
  that was not kept stays on the tab behind a download button. The video's address
  changes with each kept video, so a player never mixes two of them.
- **The RTSP picture source is gone.** A Buddy3D camera now sends its
  pictures to Connect itself through Prusa's **Buddy3D camera** extension,
  and they reach this extension like any other camera's. The
  `camera_hosts` and `camera_streams` settings, the RTSP section of the tab
  and the egress are removed; an update drops the two settings. The camera
  logins the RTSP source kept are deleted from the data folder. The tab
  suggests matching *snapshot every* to a Buddy3D camera's picture interval.
- `video_crf` keeps its scale (0 best, 51 worst); the browser turns it into a
  bitrate.
- **A frame of a camera the caller may not see is never served through a
  race.** A recording notes a camera before it writes that camera's first
  frame, and the frames route reads the record again once it found the file.
- **A camera named `rtsp` is a camera like any other.** In a recording made
  by 0.4.x of a printer that had an RTSP source, that source is kept apart
  under a marker no camera can be named, and observing the printer still
  covers it. A 0.4.x recording of a printer whose RTSP source had been
  removed before the update is shown only to who may see a camera named
  `rtsp`, which usually means to nobody.
- After a restart, a recording whose print ended while the module was down
  is closed even when the printer already prints the next job, and the next
  job gets a recording of its own. A printer whose jobs cannot be read at
  that moment keeps its recording as it was.
- **Needs Prusa Connect 0.1.0-beta.2 or later** (`require: core`), the first
  that stages an upload to disk.
- The memory budget is 512 MiB (it was 1024 for ffmpeg), and at most two
  snapshots are read and re-encoded at once. A snapshot too large to read no
  longer uses up a frame interval.
- `GET /status` no longer reports `ffmpeg`. A record carries `video_fps` and
  `needs_video`, and `GET /timelapses?printer=` answers `can_operate` and
  `max_video_bytes`. Listings hold at most 200 records, with names cut to 200
  characters.
- Recordings of 0.4.x keep their videos; one whose server-side assembly
  failed can be given a video with **Make video**.

## 0.4.5

0.4.4 was not published; 0.4.5 is 0.4.4 with these changes:

- The RTSP connection check no longer lists two cloud providers' metadata
  addresses by number. It still refuses loopback, link-local (where cloud
  metadata services usually are), NAT64, 6to4 and Teredo addresses, and the
  extension only ever connects to a host an administrator listed in
  `camera_hosts`.
- Looking ffmpeg up on the server happens in one place.

## 0.4.4

(0.4.3 was a local test build and was never released.)

- **A camera's frames are shown only to who may see the camera.** A
  recording notes every Connect camera it holds frames of, and the record,
  its video and its frames are shown, listed or deleted only for a caller who
  may observe the printer and every one of those cameras (a camera is a
  device of its own, whose grants an administrator may withdraw apart from
  the printer's). Frames of the printer's RTSP stream need the printer
  alone. A recording made before recordings noted their cameras is shown to
  nobody; `keep_prints` removes it in time.
- **Picking a camera needs permission to see it.** `POST /sources` checks that
  the caller may observe the camera named, besides operating the printer. A
  camera that sends its snapshots without a printer feeds every printer
  whose source was saved with that check, so naming it on one printer takes
  nothing from another; a source saved by an earlier version keeps working
  for snapshots that name their printer, and needs to be saved again to take
  a printer-less camera's. An empty recording says so without naming the
  camera. The camera's name and when it last sent a picture are shown only
  to a caller who may observe that camera. A printer's own frame interval is
  at least 5 seconds, and it is kept for a printer with no camera picked.
- **The administrator assigns each printer its RTSP stream.** The new
  `camera_streams` setting holds `<printer-id>=<host>/<path>` entries, and
  `camera_hosts` lists the hosts those streams may be on (the declared
  egress). A printer's frames come only from the stream assigned to it, read
  again before every frame; on the Timelapse tab a person who may operate
  the printer only turns the RTSP source on and types the camera's user name
  and password. Nobody picks a host or a path on a tab, so the operator of
  one printer cannot use another printer's camera. A source saved by 0.4.2
  keeps its user name and password; its stream is now the assigned one.
- **Recordings are capped.** New option `max_frames` (default 3600, ten hours
  at the default interval; at most 20000). A print that reaches it is thinned
  instead of growing: every other frame is dropped and the capture rate
  halves, again each time the limit is reached, so the timelapse still
  covers the whole print. Thinning only deletes; the frames are renumbered
  for ffmpeg once, right before the video is assembled, and a recording takes
  no more frames once its assembly starts.
- **Every frame is re-encoded before it is saved.** A frame must be a JPEG
  declaring at most 4096 pixels a side and 4096 by 2160 in all; the module
  decodes it and saves a JPEG of its own making, so nothing else a camera's
  file held (such as a second, larger image) reaches ffmpeg.
- **`keep_prints` applies to each printer on its own** (1 to 50), so one
  printer's jobs never delete another printer's timelapses.
- **Video assembly stays inside the memory budget**: ffmpeg decodes with one
  thread and refuses a picture over the size above, fits every picture
  inside 1920 by 1080 (portrait ones too) and reads only the frames
  directory. Measured: about 300 MB for 4K landscape frames and 170 MB for
  portrait ones. A recording whose assembly did not finish twice is marked
  failed instead of being tried again at every start. ffmpeg's own output is
  not shown. `max_frame_bytes` is at most 8 MiB.
- **RTSP cameras: the extension reads the stream itself, and ffmpeg has no
  network access.** For each frame the extension opens one TCP connection,
  to the camera's host on port 554, and speaks RTSP itself, logging in with
  Digest only (Basic would send the password readable); a redirect (to this
  host or any other) or a stream description naming another host never
  leads to a second connection. It takes the first complete H.264 or H.265
  keyframe, checks the coded picture size its parameter sets declare (at
  most 4096 pixels a side and 4096 by 2160 in all, before any cropping),
  and hands only those bytes to ffmpeg on its stdin, which decodes them with
  one thread. ffmpeg may open nothing but its pipes, and no address or
  credential is on any command line. What a camera sends never reaches a log
  line, and a fault while reading it fails that frame only. Only `rtsp://`
  is accepted, on port 554 or with no port; a host ffmpeg and the check could
  read differently (such as `host:8080:554`) is refused, and so are
  loopback, link-local, NAT64, 6to4, Teredo and cloud-metadata addresses,
  also when a name resolves to one at connect time. At most two grabs run at
  once, each bounded to 20 seconds, and a printer's interval is at least 5
  seconds.
- **No credential is shown.** The user name and password are shown only as
  `xxxxx`, and the assigned stream with everything but its host hidden.
  Errors and log lines carry fixed sentences only, never the address or what
  a camera or ffmpeg said, and an error that could name a server path is
  answered generically.
- **Logins are not retried.** A camera that refuses the user name or
  password is not asked again until other credentials are saved, and then,
  while the extension runs, not before five minutes have passed, whatever is
  saved or removed in between; saving the same credentials again changes
  nothing.
- **Every route but `/healthz` refuses a request that names no caller**,
  before anything is asked or read. A record that does not exist answers as
  slowly as one the caller may not see, so the time of an answer does not
  tell which ids exist. Frames and videos are served with
  `X-Content-Type-Options: nosniff`.
- The `timelapse.ready` event names no printer, record or time, since the
  host delivers it to every viewer of the extension: it says that a
  timelapse is ready, and the Timelapse tab shows which.
- The recordings and sources indexes are written atomically, and error
  messages no longer show the server's data path.

## 0.4.2

Cameras that only stream RTSP, such as the Buddy3D camera, give frames again,
and the module says when a camera gives none. Includes every change of 0.3.2,
which was not released on its own. (0.4.0 and 0.4.1 were local test builds and
were never released.)

- **RTSP cameras work again.** 0.1.x pulled frames from a camera's RTSP stream
  itself. 0.3.1 stopped doing that and copied only the pictures Connect
  records, expecting Connect to make them from the stream. Connect does not:
  a camera's `stream_url` only feeds the live view, so an RTSP-only camera had
  no pictures and its timelapses came out empty. On the Timelapse tab a
  printer's **Picture source** is now either Connect's pictures of its camera
  or an **RTSP address**: the module takes one frame per frame interval from it
  with the server's ffmpeg, **only while the printer records**, and saves it
  straight into the recording. Nothing is handed to Connect, so taking frames
  needs no permission on the printer or the camera.
- The address is typed on the tab and kept in `rtsp-sources.json` in the
  module's data directory, so a password is never read back from the server's
  masked camera settings; a password sent back as `xxxxx` keeps the stored one.
  Unlike 0.1.x, no `rtsp_hosts` setting has to be filled in first.
- **A camera that refuses the login is not asked again** until new
  credentials are saved (some cameras lock the account after failed logins).
  Other failures back off from the interval up to 5 minutes. Passwords are
  masked in every answer and log line, ffmpeg's messages included.
- **Routes** `GET /rtsp-sources`, `GET/POST/DELETE /rtsp-sources/{printer}`.
  They ask access.check about the caller on the printer: observe to read,
  operate to change. With no access client or any error the answer is no.
- **The picture source panel shows the source in use** at all times, and says
  "Not saved yet" while a choice on it differs from what is saved.
- **A snapshot Connect announces again is skipped.** While a camera sends no
  new picture, Connect announces the same stored still again at every
  `snapshot_every`; earlier versions saved each copy, filling a timelapse with
  one frozen frame.
- **Warning on the tab** while a print records and no new picture of its
  camera has arrived for three frame intervals (at least a minute).
  `GET /sources` carries `last_snapshot_at`. A print that ends with no frames
  names the two causes (no `snapshot_every`, or an RTSP-only camera without an
  RTSP source).
- The tab no longer edits a camera's `stream_url`; it still sets
  `snapshot_every` when the picture source is Connect's pictures.
- **Manifest**: permissions stay `observe` and `read_storage`; `operate` is
  only under `checks` (whether the caller may operate a printer). New option
  `camera_hosts`, an optional allowlist of RTSP camera hosts, which the new
  `egress` entry names (RTSP, ports 554 and 322, from the process).
- The warning now reads "100% vibecoded, mostly by Mistral Large 4".

## 0.3.2

Access checks on every read route, and fixes. Not released on its own; included in 0.4.2.

- **The read routes now check their caller.** `GET /timelapses`,
  `GET /timelapses/{id}`, `GET /timelapses/{id}/video`,
  `GET /timelapses/{id}/frames/{name}`, `GET /sources` and `GET /status` ask
  `access.check` whether the caller may **observe** the printer the record
  belongs to — the read action every role that reads anything on a printer
  holds — with the principal the host authorized for the request.
  - The two listings (`/timelapses` without `?printer`, and `/sources`) are
    filtered to the printers the caller may observe, and `/status` narrows its
    `recording` map and `sessions_kept` the same way.
  - A listing narrowed by `?printer=<id>` answers 403 when the caller may not
    observe that printer (`/timelapses?printer=…`, `/sources?printer=…`). The
    answer does not depend on whether the printer exists, so it is not a probe.
  - A route that answers with a stored record answers **404, with the same
    body as an id this module does not hold**, when the record belongs to a
    printer the caller may not observe: one record, its video, its frames, and
    `DELETE` too. A 403 there would confirm that a record exists, and for the
    video whether it has one.
  - Each printer is asked about once per request, so a listing costs one
    question per printer and not one per record.
  - A request with no principal at all is refused rather than asked about:
    `access.check` reads an empty subject as the instance itself, which holds
    `observe` across the fleet. The mount always resolves a principal, so this
    only closes a hole that could not otherwise be reached.
  - With no access client at all (or any error from the host) the answer is
    no: the module serves no records rather than every record.
  - The action is `observe` — the read floor of the device role layer; the
    authorization vocabulary has no `view` action on a printer. It stays under
    `permissions` and not under `checks` because this module reads devices
    itself to list them and follow the event stream, and the manifest parser
    refuses an action named by both keys (`sdk/manifest`, `readRequests`),
    while `access.check` answers a question about an action of either list
    (`internal/app/moduleaccess.go`, and ADR `20261106-jnb` rules 2 and 7).
    `checks:` is for an action a module only asks about and never takes.
- **The browser half names every address it fetches.** The Timelapse tab calls
  its own mount inline, `fetch(\`${mount}/settings\`)` and so on, instead of a
  computed variable, so the target can be read in the source and in the built
  bundle. The tab reaches only its own mount on the origin that served it, so
  no `egress` entry is declared for it.
- Two `Range` defects in the shared file server: `bytes=-0` selects nothing and
  is now answered 416 instead of serving the whole file, and a file truncated
  between the stat and the read is now answered with the bytes that are there
  instead of a zero-padded buffer.
- The video element and the Download button build the same
  `${mount}/timelapses/<id>/video` address the tab already used for delete, so
  one shape serves playback, download and the route listing.
- The release is rebuilt from these sources; `module.yaml`, the binary's
  reported version and `openapi.json` all say 0.3.2.

No upgrade note: no option, event or permission changed. The only manifest
edit is a comment.

## 0.3.1

- The AI-use warning ("100% vibecoded by Mistral Large 4 …") now shows on the
  Timelapse guide page and in the repository README.

- The module no longer pulls RTSP streams itself. Frames are always copied
  from the snapshots the Connect server records for the printer's camera
  (`camera.snapshot.captured`), so the module declares **no egress** and the
  global `rtsp_hosts` option is gone from the settings page.
- The Timelapse tab now configures the camera completely: pick the camera,
  set its stream URL (e.g. `rtsp://192.0.2.10/live`) and snapshot cadence
  (`snapshot_every`); saving writes them through the server's camera API
  (`PUT /api/v1/cameras/{name}`), and the server pulls the stream and records
  the snapshots locally. ffmpeg is now only needed to assemble the videos.
- Fix: the recording line on the Timelapse tab showed "0 frames saved" while
  recording; the live count is now read back from the store.
- New "Timelapse guide" page in the left-hand Extensions menu: where the tab
  is, how to configure the camera, how to watch and download the timelapses.
- Each recording card has a **Download** button (the video route answers
  ranged chunks, so the tab fetches the chunks and joins them into one file).
- A print that ended with zero frames now says why when a camera was picked
  ("no snapshot from camera X arrived during the print") instead of a bare
  "empty"; the camera name is trimmed before it is stored.
- Tab errors: a non-2xx answer from a module route (e.g. 503 while the module
  starts) is now shown as an error instead of silently rendering defaults.
- Fix (crash on assembly): the instance was killed as over-memory while ffmpeg
  assembled the video (x264 at 1080p+ with default per-core threading exceeds
  256 MiB, and the host counts the child process toward the module's budget).
  `memory_mib` is now 1024 and the ffmpeg invocation caps the *encoder* (the
  flags sit after `-i`): `-threads 2 -filter_threads 2 -x264-params
  rc-lookahead=20`. The assembly timeout now grows with the frame count, and
  in-flight snapshot reads are capped at 4. A panic in the background assembly
  now marks the session failed instead of taking the module process down.
- `frame_interval_seconds` and `video_fps` moved off the global settings page:
  they are now per-printer, set on the Timelapse tab next to the camera
  (defaults 10 s / 24 fps apply to printers without a saved row). The global
  options left are `enabled`, `video_crf`, `keep_prints`, `max_frame_bytes`.

Upgrade note: if your instance config block still names a key the 0.3.1
manifest no longer declares — `rtsp_hosts`, `frame_interval_seconds`, or
`video_fps` from 0.1.x — remove it: the host refuses an unknown config key and
names it in the refusal. The capture interval and video fps now live on each
printer's Timelapse tab.

## 0.1.2

- `rtsp_hosts` entries may now be whole stream URLs (`rtsp://192.0.2.10/live`),
  not only bare hosts (`192.0.2.10`): URL entries are matched by hostname,
  case-insensitively. Pasting the camera's stream URL into the setting now works.

## 0.1.1

- Timelapse tab: loading one failed call (e.g. the module still starting) no
  longer blanks the camera list; each request is fetched independently and
  errors are shown. The camera dropdown now says explicitly when no camera is
  declared for the printer, and Save is disabled until a camera is picked.

## 0.1.0

Initial release.

- While a printer prints, one camera frame is saved every
  `frame_interval_seconds`: pulled from the camera's RTSP stream with the
  server's ffmpeg (host allowlisted in `rtsp_hosts`), or copied from the
  `camera.snapshot.captured` events of cameras the server records itself
  (pushed photos, HTTP `snapshot_url`).
- When the print settles, the frames are assembled into one H.264 MP4
  (`video_fps`, `video_crf`) with ffmpeg, and a `<namespace>/timelapse.ready`
  event is published on the stream.
- The last `keep_prints` prints are retained (frames and video) in the
  module's data directory; older ones are deleted automatically.
- A "Timelapse" tab on every printer's page shows the live recording, plays
  the retained videos and picks the camera input per printer.
- Module routes serve the video and frames with HTTP Range support in chunks
  of at most 512 KiB (one module answer carries at most 1 MiB).
