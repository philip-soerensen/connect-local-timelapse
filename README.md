# connect-timelapse

> **Warning: This project was 100% vibecoded, mostly by Mistral Large 4.** I have done my best to check
> that everything works and behaves as intended, but consider this potential AI slop.
> There may be bugs.

A [Prusa Connect Local](https://www.prusa3d.com/p/connect/connect-local/) extension that records
a **timelapse video of every print** from the printer's camera.

- While a print runs, one frame per configured interval is saved from the pictures the Connect
  server records for the printer's camera (pushed photos or an HTTP `snapshot_url`, recorded at the
  camera's `snapshot_every`).
- Connect makes no pictures out of an RTSP stream. For a camera that only streams RTSP (such as the
  Buddy3D camera), an administrator assigns the printer its stream in the `camera_streams` setting
  (`<printer-id>=<host>/<path>` entries, the host listed in `camera_hosts`), and the printer's
  operator turns its **RTSP picture source** on in the Timelapse tab, typing only the camera's user
  name and password: the module reads the stream itself (RTSP over TCP, port 554, Digest login, no
  redirects) only while the printer records, and has ffmpeg decode one keyframe per interval from a
  pipe. Taking frames needs no permission on the printer.
- When the print ends, the frames are assembled into one H.264 MP4 with `ffmpeg` on the server.
- The last few prints are kept (`keep_prints`); older ones are deleted automatically. One recording
  holds at most `max_frames` frames (default 3600): a longer print is thinned to half the rate
  instead of growing, so it still covers the whole print.
- A **Timelapse** tab on each printer's page configures the camera (RTSP stream or snapshot cadence,
  frame interval, video fps), warns when a recording camera sends no pictures, shows the live recording state, and plays/downloads/deletes the
  retained videos. A **Timelapse guide** page sits in the Extensions menu.
- Every route checks its caller: the recordings of a printer are served only to somebody who may
  **observe** that printer and every camera the recording holds frames of, and the listings are
  filtered to what the caller may see.

## Install

From the Prusa Plugin Marketplace (once published), or from a local release — see
[GUIDE.md](GUIDE.md) for building a release and installing it on a server running Prusa Connect
Local as a systemd service.

## License

MIT — see [LICENSE](LICENSE).
