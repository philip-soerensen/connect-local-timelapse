# GUIDE — build connect-timelapse and install it on a Linux server running Prusa Connect Local as a systemd service

Assumed layout (the one `docs/src/content/docs/install-from-a-release.md` in
`prusa-connect/` sets up):

```
/var/lib/prusa-connect/bin/prusa-connect   # the server binary (user prusa-connect)
/etc/prusa-connect/config.yaml             # main config
/etc/prusa-connect/config.d/               # machine-owned overlay (module declarations land here)
/var/lib/prusa-connect                     # state, incl. core.modules and module-data
systemctl unit: prusa-connect.service
```

API base: `http://<server>:<port>/api/v1` — the port your server listens on
(default 8080; some installs listen on another port). Bearer token: mint one in
the web UI under Settings, or `POST /api/v1/auth/credentials`.

---

## 1. Build the release (any machine with Go >= 1.24 and Node 20+ for the UI)

```sh
cd connect-local-extensions/connect-timelapse
# go.mod replaces the SDK with the local prusa-connect checkout:
#   replace github.com/prusa3d/prusa-connect/sdk => ../prusa-connect/sdk

export PATH=$PATH:$HOME/.local/go/bin

# tests: manifest + openapi parse with the host's own parsers, store unit tests
go test -buildvcs=false ./...

# browser bundle -> ui/dist (module.yaml + ui/index.js)
cd ui && npm ci && npm run build && cd ..

# binaries, one per platform in module.yaml
mkdir -p release/ui
for p in linux_amd64 linux_arm64 darwin_amd64 darwin_arm64 windows_amd64; do
  GOOS=${p%_*} GOARCH=${p#*_} CGO_ENABLED=0 \
    go build -buildvcs=false -trimpath -o "release/connect-timelapse_${p}" .
done
mv release/connect-timelapse_windows_amd64 release/connect-timelapse_windows_amd64.exe
cp module.yaml LICENSE README.md CHANGELOG.md release/
cp ui/dist/ui/index.js release/ui/     # the bundle: entry ui/index.js under ui/
# checksums.txt in the exact format the host verifies: "<sha256>  <path>" with
# paths relative to the release root and NO "./" prefix (fs.ValidPath refuses
# "./CHANGELOG.md"). The marketplace's own tool writes that format:
python3 -I ../prusa-connect-marketplace-publish/lib/release.py checksum release
```

A release is one directory: the manifest at its root, one binary per platform
named `<name>_<GOOS>_<GOARCH>` (`.exe` on Windows), `checksums.txt` listing
every file (`prusa-connect module add` verifies it and refuses unlisted files),
and `ui/` with the bundle. `openapi.json` is NOT in the release: the fragment
travels inside the binary (`go:embed`, delivered in `plugin.info`); the
`openapi:` key in module.yaml names the file in the repository. The
marketplace's own checker is
`prusa-connect-marketplace-publish/lib/release.py` — run it locally:

```sh
python3 -I ../prusa-connect-marketplace-publish/lib/release.py inspect release
```

## 2. Copy the release to the server and install it

```sh
# on the server:
sudo install -d -m 0755 /opt/connect-timelapse-release
sudo cp -r release/. /opt/connect-timelapse-release/
sudo chown -R root:prusa-connect /opt/connect-timelapse-release
sudo chmod -R a+rX /opt/connect-timelapse-release
```

### Option A — from the Extensions page

The Extensions page lists marketplace extensions plus **one card per entry of
`core.modules_local`**. The server reads only `config.yaml` itself plus
`config.d/setup.yaml` and `config.d/resources.json` — an arbitrary `*.yaml`
dropped into `config.d/` is NOT read. So edit `/etc/prusa-connect/config.yaml`
directly, under its existing `core:` block:

```yaml
core:
  modules_local:
    github.com/philip-soerensen/connect-local-timelapse: /opt/connect-timelapse-release
```

Restart the service (`sudo systemctl restart prusa-connect`), reload the
Extensions page: a "Timelapse" card appears showing version and the permissions
it asks for (`observe`, `read_storage`, and one egress entry: RTSP to the
camera hosts listed in `camera_hosts`). Click install and approve — that writes the declaration and the
grants (viewer role for `observe`/`read_storage`, plus the data directory) and
switches the instance on. The release directory is re-read on each listing, so
dropping a rebuilt release (higher `version`) into the same directory turns
the card into an Update.

### Option B — from the command line

`prusa-connect module add` does the same without the page (works while the
server is stopped or running):

```sh
sudo /var/lib/prusa-connect/bin/prusa-connect \
  module add github.com/philip-soerensen/connect-local-timelapse@0.3.2 \
  -config /etc/prusa-connect/config.yaml \
  -from /opt/connect-timelapse-release \
  -approve
```

`-approve` writes the requested `permissions`/`events`/`data` and the org-level
grant, and switches the instance on. The namespace is derived from the module
path: `com.github.aux.philip-soerensen.connect-local-timelapse`.

Optional settings file (only the keys you want to change; all have defaults):

```sh
sudo tee /etc/prusa-connect/connect-timelapse-settings.json <<'EOF'
{
  "keep_prints": 10
}
EOF
# then add: -settings /etc/prusa-connect/connect-timelapse-settings.json
```

```sh
sudo systemctl restart prusa-connect
sudo journalctl -u prusa-connect -f        # watch the module start
```

The module's routes are mounted at
`/api/v1/modules/com.github.aux.philip-soerensen.connect-local-timelapse/`.

## 3. Requirements and first use

- A **Timelapse guide** page appears in the left-hand Extensions menu with a
  short how-to; everything is configured on the printer's Timelapse tab.
- Upgrading from 0.1.x: remove a leftover `rtsp_hosts` key from the instance
  config block (Settings → Extensions → Timelapse, or the settings file) —
  the host refuses a config key the 0.3.2 manifest no longer declares.
- **ffmpeg on the server** to assemble the videos: `sudo apt install ffmpeg`.
  (Frames are recorded without it; only the MP4 assembly needs it.)
- On a printer's page, open the **Timelapse** tab and configure everything
  there: pick the camera, set its **stream URL** (e.g.
  `rtsp://192.0.2.10/live`, optional), its **snapshot every** cadence
  (e.g. `5s`), plus this printer's **frame every (s)** and **video fps**,
  then **Save camera**. Saving writes the stream URL and cadence
  through the server's own camera API. Connect records the camera's *stills*
  (`snapshot_every`); it does **not** make stills out of an RTSP stream — the
  stream only feeds the live view. A camera that only streams RTSP (the
  Buddy3D camera) therefore needs an **RTSP picture source** on the tab: the
  module then takes the frames itself with ffmpeg while the printer records
  (see “Cameras that only stream RTSP” below).
- Print something. Frames land in
  `/var/lib/prusa-connect/config/config.d/module-data/connect-timelapse/sessions/<id>/frames/`,
  the video in `.../video.mp4`; the tab lists and plays the retained videos.

## 4. Watch it work

```sh
TOKEN=...   # bearer token
PORT=8080    # the port your server listens on
M=/api/v1/modules/com.github.aux.philip-soerensen.connect-local-timelapse
curl -H "Authorization: Bearer $TOKEN" "http://127.0.0.1:$PORT$M/status"
curl -H "Authorization: Bearer $TOKEN" "http://127.0.0.1:$PORT$M/timelapses"
# ready events on the stream:
curl -N -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:$PORT/api/v1/events?types=com.github.aux.philip-soerensen.connect-local-timelapse/timelapse.ready"
# a video plays over ranged requests (one module answer carries at most 1 MiB):
curl -H "Authorization: Bearer $TOKEN" -H "Range: bytes=0-524287" \
  "http://127.0.0.1:$PORT$M/timelapses/<id>/video" -o chunk.bin -D - | head -8
sudo journalctl -u prusa-connect -f | grep -i timelapse
```

## 5. Update / remove

```sh
# rebuild the release, bump `version` in module.yaml, re-copy to
# /opt/connect-timelapse-release, then re-run module add (Option B) or reload
# the Extensions page (Option A) and click Update.
sudo /var/lib/prusa-connect/bin/prusa-connect \
  module remove connect-timelapse -config /etc/prusa-connect/config.yaml
```

## Troubleshooting notes (learned on the failure-detector sibling)

- The Extensions page reads local releases only from `core.modules_local` in
  `config.yaml` itself — a random `*.yaml` in `config.d/` is not read.
- If an instance hangs in `starting`, the `plugin.configure` decode refused a
  key: the config block may only name keys declared in `module.yaml`'s
  `options:` list.
- Page/CLI approval grants org-level `viewer` (`observe` + `read_storage`)
  and the data directory; that is all this module needs. The per-printer
  `operate` it only *asks about* from its tab routes, for the caller — no grant
  for the module itself is needed. The read routes ask about `observe` for the
  caller, which the module already holds: whoever opens a printer's Timelapse
  tab sees that printer's recordings and nobody else's, and a person granted
  only some printers sees only those in an API listing across printers.
- The Timelapse tab writes `stream_url` + `snapshot_every` + `snapshot_storage:
  local` through `PUT /api/v1/cameras/{name}`, so the server records snapshots
  of the stream itself and the module captures `camera.snapshot.captured`
  from them. Pushed-photo cameras (and HTTP `snapshot_url`) need no stream
  URL.

---

# Reference (from the README)

## How it works

```
job.started ──► open a recording session ──► save one frame every N seconds,
                                                      │  copied out of the camera.snapshot.captured
                                                      │  events' storage (the Connect server records
                                                      │  those snapshots itself)
job.settled ──► ffmpeg assembles frames/ → video.mp4 ──► publish
              <namespace>/timelapse.ready ──► prune to the last keep_prints prints
```

- The camera is configured entirely on the printer's **Timelapse** tab. Its
  **Picture source** is either Connect's pictures of the camera (pick the
  camera and its `snapshot every`; saving writes `snapshot_every` and
  `snapshot_storage: local` through `PUT /api/v1/cameras/{name}`, so Connect
  records the pictures), or the **RTSP stream** an administrator assigned to
  the printer in `camera_streams` (see below), which the module reads one
  keyframe per frame interval from, only while the printer records. Cameras that
  push photos (`PUT /api/v1/cameras/{id}/snapshot`) or serve an HTTP
  `snapshot_url` use the first; RTSP-only cameras the second.
- **ffmpeg is required on the server** to assemble the videos
  (`apt install ffmpeg`). Without it, frames are still recorded, but no video
  is produced.
- Frames and videos live in the module's own data directory (granted at
  install). Only the last `keep_prints` prints are kept; older ones — frames
  and video — are deleted automatically when a new one is assembled.
- Videos are served from the module's routes with HTTP Range support in
  chunks of at most 512 KiB, because one module answer carries at most 1 MiB;
  the tab's `<video>` player works as usual.
- Every frame is decoded and saved again as a JPEG of the module's own
  making, after its size is checked (at most 4096 pixels a side, 4096 by 2160
  in all). Assembly decodes with one thread, fits every picture inside 1920
  by 1080 and encodes with `-threads 2`; measured, 4K frames take ffmpeg about
  300 MB, inside the module's 1024 MiB memory budget.

## Settings (instance config block / Settings → Extensions)

| key | default | what |
|---|---|---|
| `enabled` | `true` | master switch |
| `video_crf` | `23` | x264 quality (0 lossless … 51 worst) |
| `keep_prints` | `5` | how many finished prints are retained |
| `max_frame_bytes` | `8388608` | largest frame read (bytes) |
| `max_frames` | `3600` | most frames one recording keeps; a longer print is thinned |
| `camera_hosts` | empty | the hosts RTSP streams may be on (the declared egress) |
| `camera_streams` | empty | `<printer-id>=<host>/<path>` entries: each printer's RTSP stream |

## Per-printer settings (Timelapse tab only)

`frame_interval_seconds` (default 10, at least 5) and `video_fps` (default 24) are **not**
global options: each printer's values are set on its Timelapse tab and stored
in the module's data directory (`POST /sources`), falling back to the
built-in defaults for printers without a saved row.

## Permissions and egress

The module asks for `observe` (read devices, subscribe to the event stream)
and `read_storage` (read stored camera snapshots), and only *asks about*
`operate` from its routes to authorize a caller's write (e.g. picking the
camera or deleting a timelapse of a printer the caller may operate, or turning
a printer's RTSP picture source on). It never operates anything itself, so
`operate` is under `checks` only. Its one egress entry is RTSP (port 554)
from the process to the hosts listed in `camera_hosts`.

Every read route asks whether the caller may observe the printer, and for a
recording every Connect camera it holds frames of: a camera is a device of
its own, whose grants an administrator may withdraw apart from the
printer's. Frames of the printer's RTSP stream need the printer alone, since
the administrator assigned that stream to it. Every route but `/healthz`
refuses a request that names no caller.

## Cameras that only stream RTSP

A printer can take its frames from an **RTSP stream**. An administrator
assigns each printer its stream on the extension's settings (Settings,
Extensions):

```yaml
camera_hosts: 192.168.1.100
camera_streams: <printer-id>=192.168.1.100/live
```

Several entries are comma-separated. A stream is `<host>/<path>` (or
`<host>:554/<path>`, or a full `rtsp://` address) with no user name or
password; its host must be in `camera_hosts`. On the printer's Timelapse tab,
a person who may operate the printer then chooses **RTSP stream** and types
the camera's user name and password (both empty for a camera without a login,
such as the Buddy3D camera with its local stream switched on in the Prusa
app). Nobody picks a host or a path on a tab.

While the printer records, the module reads the stream itself (RTSP over TCP
to that host on port 554, Digest login only, following no redirect), has
ffmpeg decode one keyframe per frame interval from a pipe, and saves the
frame into the recording; nothing is handed to Connect, so it needs no
permission on the printer or the camera. The user names and passwords are
kept in `rtsp-sources.json` in the module's data directory and are shown
only as `xxxxx`. A camera that refuses the login is not asked again until
other credentials are saved, and then, while the extension runs, not within
five minutes of the refusal;
other failures back off up to 5 minutes. A printer with an RTSP source
ignores Connect's snapshots.

## Events

`<namespace>/timelapse.ready` (endpoint `ready`), payload `{"ready":
"timelapse"}` — published once per print when the video has been assembled.
The host delivers a module's events to every viewer of the module, so the
event names no printer, record or time; `GET /timelapses` answers which
recordings the caller may see.

## Routes

Mounted at `/api/v1/modules/<namespace>/`; see `openapi.json`:

- `GET /healthz`, `GET /status`, `GET /settings`, `GET /config`
- `GET/POST /sources` — per-printer camera input (the camera name)
- `GET /rtsp-sources`, `GET/POST/DELETE /rtsp-sources/{printer}` — a printer's
  RTSP picture source: its assigned stream (shown masked) and the camera's
  login (`{user, password}`, shown as `xxxxx`)
- `GET /timelapses`, `GET /timelapses/{id}`, `DELETE /timelapses/{id}`
- `GET /timelapses/{id}/video`, `GET /timelapses/{id}/frames/{name}` (ranged)

## UI

A **Timelapse** tab on every printer's page (`ui/`): live recording state,
camera picker with stream URL and snapshot cadence (written through the
server's camera API), retained recordings with in-page video playback and
delete.

## Install

See [GUIDE.md](GUIDE.md) for building a release and installing it on a
server running Prusa Connect Local as a systemd service. Publishing to the
Prusa Plugin Marketplace goes through
[prusa3d/prusa-connect-marketplace-publish](https://github.com/prusa3d/prusa-connect-marketplace-publish):
the release directory is `module.yaml`, one binary per platform named
`<name>_<goos>_<goarch>`, the `ui/` bundle, `checksums.txt`, and at most
`LICENSE`/`README.md`/`CHANGELOG.md` at the root — no hidden files, no
symlinks, no other root files (the OpenAPI fragment travels inside the
binary, embedded from `openapi.json`).

## License

MIT — see [LICENSE](LICENSE). This extension is mainly AI-written and provided
as-is, in good faith.
