# connect-timelapse

> **Warning: This project was 100% vibecoded, mostly by Mistral Large 4.** I have done my best to check
> that everything works and behaves as intended, but consider this potential AI slop.
> There may be bugs.

A [Prusa Connect Local](https://www.prusa3d.com/p/connect/connect-local/) extension that records
a **timelapse video of every print** from the printer's camera.

- While a print runs, one frame per configured interval is saved from the pictures the Connect
  server records for the printer's camera (pushed photos, an HTTP `snapshot_url`, or a **Buddy3D
  camera** paired through the Buddy3D camera extension), recorded at the camera's `snapshot_every`.
- When the print ends, the frames are kept. The Timelapse tab's **Make video** turns them into an
  MP4 **in the browser**, with the browser's own video encoder (WebCodecs: H.264, or VP9 where a
  browser has no H.264 encoder). A person who may operate the printer keeps it on the server, if
  the administrator approved the extension's upload route at install (up to 256 MiB, checked to be
  the MP4 the tab writes); otherwise it is downloaded. Nothing on the server decodes or encodes
  video, and the extension runs no other program, so the server needs no extra software.
- The last few prints are kept (`keep_prints`); older ones are deleted automatically. One recording
  holds at most `max_frames` frames (default 3600): a longer print is thinned to half the rate
  instead of growing, so it still covers the whole print.
- A **Timelapse** tab on each printer's page picks the camera (with its snapshot cadence, the
  frame interval and the video fps), warns when a recording camera sends no pictures, shows the
  live recording state, makes the videos, and plays/downloads/deletes them. A **Timelapse guide**
  page sits in the Extensions menu.
- Every route checks its caller: the recordings of a printer are served only to somebody who may
  **observe** that printer and every camera the recording holds frames of, the listings are
  filtered to what the caller may see, and keeping or deleting a video needs **operate** on the
  printer.

Making a video needs a browser with WebCodecs: a current Chrome, Edge, Safari or Firefox, or
PrusaSlicer 3's built-in browser.

## Install

From the Prusa Plugin Marketplace (once published), or from a local release — see
[GUIDE.md](GUIDE.md) for building a release and installing it on a server running Prusa Connect
Local as a systemd service.

## License

MIT — see [LICENSE](LICENSE).
