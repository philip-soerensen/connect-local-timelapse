# Changelog

## 0.4.2

(0.4.0 and 0.4.1 were local test builds and were never released. 0.4.0 offered a camera type and needed `operate`.)

Cameras that only stream RTSP, such as the Buddy3D camera, give frames again,
and the module says when a camera gives none. Includes every fix of 0.3.2 (the
0.3.1 review).

- **RTSP picture source.** Connect makes no pictures out of an RTSP stream:
  a camera's `stream_url` only feeds the live view, so a Buddy3D camera had no
  stills, no `camera.snapshot.captured` events and an empty timelapse. 0.3.1
  and 0.3.2 said the opposite ("the server pulls the stream and records
  snapshots"); that was wrong and is corrected in the tab, the guide, the
  README and GUIDE.md. On the Timelapse tab a printer's **Picture source** is
  now either Connect's pictures of its camera (as before) or an **RTSP
  address**: the module pulls one frame per frame interval from it with the
  server's ffmpeg, **only while the printer records**, and saves it straight
  into the recording. Nothing is handed to Connect, so taking frames needs no
  permission on the printer or the camera.
- The address is typed on the tab and kept in `rtsp-sources.json` in the
  module's data directory, so a password is never read back from the server's
  masked camera settings; a password sent back as `xxxxx` keeps the stored one.
- **A camera that refuses the login is not asked again** until new
  credentials are saved (some cameras lock the account after failed logins).
  Other failures back off from the interval up to 5 minutes. Passwords are
  masked in every answer and log line, ffmpeg's messages included.
- **Routes** `GET /rtsp-sources`, `GET/POST/DELETE /rtsp-sources/{printer}`.
  They ask access.check about the caller on the printer: observe to read,
  operate to change. With no access client or any error the answer is no.
- **Warning on the tab** while a print records and no picture of its camera
  has arrived for three frame intervals (at least a minute). `GET /sources`
  carries `last_snapshot_at`. A print that ends with no frames names the two
  causes (no `snapshot_every`, or an RTSP-only camera without an RTSP source).
- **The picture source panel shows the source in use** at all times, and says
  "Not saved yet" while a choice on it differs from what is saved, so an
  unsaved click on the radio buttons is not mistaken for the active source.
- **A snapshot Connect announces again is skipped.** While a camera sends no
  new picture, Connect announces the same stored still again at every
  `snapshot_every`; 0.3.x saved each copy, filling a timelapse with one frozen
  frame. The tab's "no picture" warning counts only new pictures too.
- The tab no longer edits a camera's `stream_url`; it still sets
  `snapshot_every` when the picture source is Connect's pictures.
- **Manifest**: permissions stay `observe` and `read_storage`; `operate` is
  only under `checks` (whether the caller may operate a printer). New option
  `camera_hosts`, an optional allowlist of RTSP camera hosts, which the new
  `egress` entry names (RTSP, ports 554 and 322, from the process). The module
  now makes outbound connections, but only to an RTSP picture source a person
  who may operate the printer set.

## 0.3.2

Fixes the findings of the 0.3.1 review.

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
  computed variable, so a release review reads the target without running the
  bundle. The 0.3.1 findings on
  `timelapse-tab.svelte:85`, `:215` and `:222` were that the address was held
  in a variable, not a connection to a third party. No `egress` entry is
  declared and none would be true: `egress` describes connections outside
  Prusa Connect, and the tab reaches its own mount on the origin that served
  it. If the check needs the namespace as a literal before it can resolve the
  address, say so in review and the mount will be inlined.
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
