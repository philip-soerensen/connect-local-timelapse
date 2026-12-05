<script lang="ts">
  // The "Timelapse guide" page in the left-hand Extensions menu. A page takes
  // no props; it is static instructions, kept minimal on purpose.
</script>

<div class="guide">
  <h1>Timelapse — how to use</h1>

  <blockquote class="warn">
    <strong>Warning: This project was 100% vibecoded, mostly by Mistral Large 4.</strong> I have done my
    best to check that everything works and behaves as intended, but consider this potential AI
    slop. There may be bugs.
  </blockquote>

  <h2>1. Give the printer a camera</h2>
  <p>
    The extension makes its frames out of the pictures Connect records of a printer's camera. Add the camera on
    the printer's <strong>Cameras</strong> tab. A <strong>Buddy3D camera</strong> is added as the type
    <em>Buddy3D camera</em> and paired through the <strong>Buddy3D camera</strong> extension (Settings,
    Extensions); once it is connected, its pictures arrive like any other camera's. Cameras that serve a snapshot
    image or push their pictures work the same way.
  </p>

  <h2>2. Configure the Timelapse tab</h2>
  <p>Open the printer's <strong>Timelapse</strong> tab and:</p>
  <ul>
    <li>pick the printer's <strong>camera</strong> from the dropdown,</li>
    <li>set <strong>snapshot every</strong> — how often Connect records a picture of it (for a Buddy3D camera, the
      same interval the camera sends its pictures at: 30 s unless you changed it),</li>
    <li>set <strong>frame every (s)</strong> and <strong>video fps</strong> — how often frames are kept during a
      print, and the frame rate of the video,</li>
    <li>click <strong>Save camera</strong>.</li>
  </ul>
  <p class="muted">While a print records, the tab warns when no picture arrives.</p>

  <h2>3. Print, then make the video</h2>
  <p>
    While a print runs, the tab shows a red <strong>● recording print …</strong> line with the live frame count.
    When the print ends, the recording shows <strong>Make video</strong>: your browser reads the frames, encodes
    them into an MP4 with its own video encoder, and, if you may operate the printer, keeps the video on the
    server so everyone who may see the printer can play it. Someone who may only watch the printer gets the video
    as a download instead. Nothing on the server encodes video, so the server needs no extra software.
  </p>
  <p class="muted">
    Making the video needs a browser with WebCodecs: a current Chrome, Edge, Safari or Firefox, or PrusaSlicer 3.
    Keep the tab open until it is done; a long print takes a minute or two.
  </p>

  <h2>4. Get the timelapse</h2>
  <p>
    Finished prints appear under <strong>Recordings</strong>. Play the video right in the page, or use
    <strong>Download</strong> to save the MP4 to your computer. <strong>Delete</strong> removes a recording. Only
    the last few prints of each printer are kept (the <code>keep_prints</code> setting); older ones are removed
    automatically.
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
