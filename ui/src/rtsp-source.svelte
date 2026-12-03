<!--
  rtsp-source.svelte is shared, byte for byte, by failure-detector and
  connect-timelapse. Edit it in one module and copy it to the other.

  A printer's picture source: Connect's pictures of its camera, or the RTSP
  stream an administrator assigned to this printer in the extension's
  camera_streams setting, which this module pulls frames from itself
  (feed.go). Connect makes no pictures out of an RTSP stream, so a camera that
  only streams RTSP, such as the Buddy3D camera, needs the second. Nobody
  picks a host or a path here: a person who may operate the printer only
  turns the source on and types the camera's user name and password, which
  the module keeps and shows only as xxxxx. Nothing is handed to Connect:
  taking the frames needs no permission on the printer.

  usingRtsp is bound by the tab, so it can hide what only Connect's pictures
  need.
-->
<script lang="ts">
  import StreamHints from './stream-hints.svelte';

  interface Props {
    deviceId: string;
    /** What the frames are taken for, for the hint: "while it prints". */
    when?: string;
    usingRtsp?: boolean;
  }
  let { deviceId, when = 'while it prints', usingRtsp = $bindable(false) }: Props = $props();

  // The bundle is served under /api/v1/modules/<namespace>/ui/.
  const ns = new URL(import.meta.url).pathname.split('/')[4];
  const mount = `/api/v1/modules/${ns}`;
  const mask = 'xxxxx';

  interface Source {
    printer: string;
    saved: boolean;
    assigned: boolean;
    problem?: string;
    stream?: string;
    host?: string;
    user: string;
    password: string;
    last_frame?: string;
    last_error?: string;
    stopped?: boolean;
    next_login?: string;
  }

  let source = $state<Source | null>(null);
  let mode = $state<'connect' | 'rtsp'>('connect');
  let user = $state('');
  let password = $state('');
  let busy = $state(false);
  let error = $state('');
  let notice = $state('');
  let filled = false;

  // What the server holds: the panel shows it at all times, so a choice on
  // the radio buttons that is not saved yet is never mistaken for the one in
  // use.
  const saved = $derived<'connect' | 'rtsp'>(source?.saved ? 'rtsp' : 'connect');
  const dirty = $derived(
    mode !== saved ||
      (mode === 'rtsp' && (user !== (source?.user ?? '') || password !== (source?.password ?? ''))),
  );

  $effect(() => {
    // The tab follows what is in use, not an unsaved choice.
    usingRtsp = saved === 'rtsp';
  });

  async function load() {
    try {
      const r = await fetch(`${mount}/rtsp-sources/${encodeURIComponent(deviceId)}`);
      source = r.ok ? await r.json() : null;
      if (!filled) {
        // Prefill once, so the poll does not undo what is being typed.
        mode = source?.saved ? 'rtsp' : 'connect';
        user = source?.user ?? '';
        password = source?.password ?? '';
        filled = true;
      }
    } catch (e: any) {
      error = String(e?.message ?? e);
    }
  }

  async function answer(r: Response) {
    if (r.ok) return;
    const body = await r.json().catch(() => ({}));
    throw new Error(body.error ?? `the module answered ${r.status}`);
  }

  async function save() {
    busy = true;
    error = '';
    notice = '';
    try {
      if (mode === 'rtsp') {
        await answer(
          await fetch(`${mount}/rtsp-sources/${encodeURIComponent(deviceId)}`, {
            method: 'POST',
            headers: { 'content-type': 'application/json' },
            body: JSON.stringify({ user, password }),
          }),
        );
        notice = `Saved. Frames are taken from the assigned stream ${when}.`;
      } else if (source?.saved) {
        await answer(await fetch(`${mount}/rtsp-sources/${encodeURIComponent(deviceId)}`, { method: 'DELETE' }));
        notice = "Saved. Frames come from Connect's pictures of the camera again.";
      }
      filled = false;
      await load();
    } catch (e: any) {
      error = String(e?.message ?? e);
    } finally {
      busy = false;
    }
  }

  const at = (iso?: string) => (iso ? new Date(iso).toLocaleString() : 'never');

  $effect(() => {
    void deviceId;
    filled = false;
    load();
    const t = setInterval(load, 10000);
    return () => clearInterval(t);
  });
</script>

<div class="source">
  <p class="inuse">
    In use:
    {#if source?.saved}
      <strong>RTSP stream</strong> {source.stream ?? ''}
    {:else}
      <strong>Connect's pictures of the camera</strong>
    {/if}
  </p>
  <div class="row">
    <span>Picture source</span>
    <label><input type="radio" bind:group={mode} value="connect" /> Connect's pictures of the camera</label>
    <label><input type="radio" bind:group={mode} value="rtsp" /> RTSP stream</label>
  </div>
  {#if mode === 'rtsp'}
    {#if source?.assigned}
      <p>Assigned stream: <code>{source.stream}</code></p>
    {:else}
      <p class="err">{source?.problem ?? 'No RTSP stream is assigned to this printer.'}</p>
      <p class="muted small">
        An administrator assigns the stream on the extension's settings (Settings, Extensions): add
        <code>{deviceId}=&lt;camera host&gt;/&lt;path&gt;</code> to <code>camera_streams</code>, for example
        <code>{deviceId}=192.168.1.100/live</code> for a Buddy3D camera, and the camera host to
        <code>camera_hosts</code>. Only port 554 is used.
      </p>
      <StreamHints printer={deviceId} />
    {/if}
    <div class="row">
      <label>
        User name
        <input type="text" bind:value={user} autocomplete="off" spellcheck="false" placeholder="none" />
      </label>
      <label>
        Password
        <input type="password" bind:value={password} autocomplete="new-password" placeholder="none" />
      </label>
    </div>
    <p class="muted small">
      For a camera that only streams RTSP. The module takes the frames itself, {when}, from the stream the
      administrator assigned; only the camera's login is set here. A saved user name or password is shown as
      {mask}: leave it so to keep it. Leave both empty for a camera without a login, such as the Buddy3D camera
      (its local stream switched on in the Prusa app). The login is Digest only.
    </p>
    {#if source?.saved}
      <p class:err={!!source.last_error} class:ok={!source.last_error && !!source.last_frame}>
        {#if source.stopped}
          Stopped: the camera refused the user name or password. Type them again and save{#if source.next_login}; the camera is asked again after {at(source.next_login)}{/if}.
        {:else if source.next_login}
          The camera refused a login: it is asked again after {at(source.next_login)}.
        {:else if source.last_error}
          Last attempt failed: {source.last_error}
        {:else if source.last_frame}
          Last frame: {at(source.last_frame)}
        {:else}
          No frame yet: frames are taken {when}.
        {/if}
      </p>
    {/if}
  {:else}
    <p class="muted small">
      Frames come from the pictures Connect records of the camera (its snapshot_every setting). A camera that only
      streams RTSP has none: choose RTSP stream for it.
    </p>
  {/if}
  <div class="row">
    <button onclick={save} disabled={busy || !dirty || (mode === 'rtsp' && !source?.assigned)}>
      Save picture source
    </button>
    {#if dirty}
      <span class="warn">Not saved yet: the source in use is still the one shown above.</span>
    {/if}
  </div>
  {#if notice}<p class="ok">{notice}</p>{/if}
  {#if error}<p class="err">{error}</p>{/if}
</div>

<style>
  .source {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
    font-size: 0.875rem;
  }
  .row {
    display: flex;
    flex-wrap: wrap;
    gap: 1rem;
    align-items: center;
  }
  label {
    display: flex;
    gap: 0.4rem;
    align-items: center;
  }
  label.wide input {
    flex: 1;
    min-width: 18rem;
  }
  .muted {
    color: #888;
  }
  .small {
    font-size: 0.75rem;
  }
  .err {
    color: #c00;
  }
  .ok {
    color: #2a2;
  }
  .warn {
    color: #c80;
    font-size: 0.75rem;
  }
  .inuse {
    margin: 0;
  }
</style>
