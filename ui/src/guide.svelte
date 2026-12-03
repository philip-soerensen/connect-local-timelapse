<script lang="ts">
  // The "Timelapse guide" page in the left-hand Extensions menu. A page takes
  // no props; it is static instructions, kept minimal on purpose, plus the
  // suggested RTSP settings (stream-hints.svelte).
  import StreamHints from './stream-hints.svelte';
</script>

<div class="guide">
  <h1>Timelapse — how to use</h1>

  <blockquote class="warn">
    <strong>Warning: This project was 100% vibecoded, mostly by Mistral Large 4.</strong> I have done my
    best to check that everything works and behaves as intended, but consider this potential AI
    slop. There may be bugs.
  </blockquote>

  <h2>1. Open the tab</h2>
  <p>
    Go to any printer's page in Prusa Connect and open the <strong>Timelapse</strong> tab.
    Everything about timelapses lives there.
  </p>

  <h2>2. Configure the camera</h2>
  <p>On the Timelapse tab:</p>
  <ul>
    <li>pick the printer's <strong>camera</strong> from the dropdown,</li>
    <li>if it only streams RTSP (such as the Buddy3D camera), have an administrator assign the printer its stream on the extension's settings (Settings, Extensions): an entry <code>&lt;printer-id&gt;=&lt;camera host&gt;/&lt;path&gt;</code> in <code>camera_streams</code> (e.g. <code>&lt;printer-id&gt;=192.168.1.100/live</code>; the RTSP form on the tab shows it ready to copy) and the camera host in <code>camera_hosts</code>. Then set <strong>Picture source</strong> to <strong>RTSP stream</strong>, type the camera's user name and password (both empty for the Buddy3D camera, with its local stream switched on in the Prusa app) and click <strong>Save picture source</strong> — the module then takes the frames itself while the printer records. Connect makes no pictures out of an RTSP stream by itself;</li>
    <li>for any other camera, set <strong>snapshot every</strong> (e.g. <code>5s</code>) — how often Connect records a picture of it,</li>
    <li>set <strong>frame every (s)</strong> and <strong>video fps</strong> — how often frames are captured during a print and the frame rate of the final video,</li>
    <li>click <strong>Save camera</strong>.</li>
  </ul>
  <p class="muted">
    Cameras that push photos or serve a single snapshot image need neither the RTSP source nor
    ffmpeg for pictures. While a print records, the tab warns when no picture arrives, and the RTSP
    source shows when it took its last frame or why it could not.
  </p>

  <h3>RTSP streams: what the administrator sets</h3>
  <p>
    Which stream a printer's frames come from is an administrator's choice, made once on the extension's settings
    (Settings, Extensions, Timelapse):
  </p>
  <ul>
    <li><code>camera_hosts</code>: the camera hosts, e.g. <code>192.168.1.100</code>;</li>
    <li><code>camera_streams</code>: one <code>&lt;printer-id&gt;=&lt;host&gt;/&lt;path&gt;</code> entry per printer, e.g.
      <code>&lt;printer-id&gt;=192.168.1.100/live</code>.</li>
  </ul>
  <p>Several entries are separated by commas. No user name or password goes there: it is typed on the printer's tab.</p>
  <StreamHints />

  <h2>3. Print and watch</h2>
  <p>
    While a print runs, the tab shows a red <strong>● recording print …</strong> line with the
    live frame count. When the print ends, the frames are assembled into one MP4
    (this needs <code>ffmpeg</code> installed on the server).
  </p>

  <h2>4. Get the timelapse</h2>
  <p>
    Finished prints appear under <strong>Recordings</strong>. Play the video right in the page,
    or use <strong>Download</strong> to save the MP4 to your computer. <strong>Delete</strong>
    removes a recording. Only the last few prints are kept (the <code>keep_prints</code>
    setting); older ones are removed automatically.
  </p>
</div>

<style>
  .guide {
    max-width: 42rem;
    padding: 1.5rem;
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
    font-size: 0.9375rem;
    line-height: 1.5;
  }
  h1 {
    font-size: 1.25rem;
    font-weight: 650;
  }
  h2 {
    font-size: 1rem;
    font-weight: 600;
    margin-top: 0.75rem;
  }
  ul {
    padding-left: 1.25rem;
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
  }
  .muted {
    color: #888;
  }
  code {
    background: rgb(128 128 128 / 0.18);
    padding: 0 0.3rem;
    border-radius: 4px;
  }
  .warn {
    border-left: 3px solid #c90;
    /* translucent amber reads on both light and dark themes */
    background: rgb(255 170 0 / 0.14);
    color: inherit;
    padding: 0.5rem 0.75rem;
  }
</style>
