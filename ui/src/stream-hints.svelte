<!--
  stream-hints.svelte is shared, byte for byte, by failure-detector and
  connect-timelapse. Edit it in one module and copy it to the other.

  Suggests the camera_hosts and camera_streams settings, for an
  administrator to copy into the extension's settings (Settings,
  Extensions). It reads the cameras Connect already knows, with the
  signed-in person's own access, through the host's client: their RTSP
  addresses and the printers they belong to. A person who may not see the
  cameras' settings gets no suggestion.

  It only suggests: nothing here saves a setting, and the module itself
  never assigns a stream. A suggestion holds no user name or password (those
  are typed on the printer's tab), and an address the extension would refuse
  (another port, a masked credential in its path) is shown with the reason
  instead of a line to copy.

  printer narrows it to one printer (the RTSP source panel); without it,
  every printer the person may see is listed (the guide page).
-->
<script lang="ts">
  import { heldHost } from './host';

  interface Props {
    printer?: string;
  }
  let { printer = '' }: Props = $props();

  // The bundle is served under /api/v1/modules/<namespace>/ui/.
  const ns = new URL(import.meta.url).pathname.split('/')[4];
  const mount = `/api/v1/modules/${ns}`;

  interface Hint {
    printer: string;
    printerName: string;
    camera: string;
    host?: string;
    entry?: string;
    problem?: string;
    assigned?: boolean;
  }

  let hints = $state<Hint[]>([]);
  let loaded = $state(false);
  let error = $state('');
  let copied = $state('');

  // hintOf turns one camera's RTSP address into a camera_streams entry, or
  // says why the extension would refuse it. The user name and password are
  // never part of it.
  function hintOf(printerId: string, printerName: string, camera: string, raw: string): Hint | null {
    const h: Hint = { printer: printerId, printerName, camera };
    const addr = raw.trim();
    if (!/^rtsp:\/\//i.test(addr)) return null;
    let u: URL;
    try {
      u = new URL(addr);
    } catch {
      h.problem = 'its address could not be read';
      return h;
    }
    const host = u.hostname;
    if (!host) {
      h.problem = 'its address names no host';
      return h;
    }
    if (u.port && u.port !== '554') {
      h.problem = `it streams on port ${u.port}; this extension uses port 554 only`;
      return h;
    }
    const rest = u.pathname + u.search;
    if (u.hash) {
      h.problem = 'its address has a fragment (#), which RTSP does not use';
      return h;
    }
    if (rest.includes('xxxxx')) {
      h.problem = 'its path or query holds a masked credential: write its entry by hand';
      return h;
    }
    if (rest.includes(',') || /\s/.test(rest)) {
      h.problem = 'its path holds a comma or a space, which the setting cannot hold';
      return h;
    }
    h.host = host;
    h.entry = `${printerId}=${host}${u.port ? ':554' : ''}${rest === '/' ? '' : rest}`;
    return h;
  }

  async function load() {
    error = '';
    try {
      const client = heldHost().client;
      const signal = heldHost().signal;
      const [cams, settings, devices] = await Promise.all([
        client.listCameras(printer ? { query: { device: printer } } : {}, signal).catch(() => ({ items: [] })),
        client.listCameraSettings({}, signal),
        client.listDevices({}, signal).catch(() => ({ items: [] })),
      ]);
      const names = new Map<string, string>();
      for (const d of ((devices as any).items ?? []) as any[]) {
        if (d?.id) names.set(String(d.id), String(d.name ?? d.id));
      }
      const deviceOf = new Map<string, string>();
      for (const c of ((cams as any).items ?? []) as any[]) {
        if (c?.name && c?.device_id) deviceOf.set(String(c.name), String(c.device_id));
      }
      const out: Hint[] = [];
      for (const s of ((settings as any).items ?? []) as any[]) {
        const cfg = s?.config ?? {};
        const owner = String(cfg.printer ?? deviceOf.get(String(s?.name)) ?? '');
        if (!owner || (printer && owner !== printer)) continue;
        const raw = typeof cfg.url === 'string' ? cfg.url : typeof cfg.stream_url === 'string' ? cfg.stream_url : '';
        const h = hintOf(owner, names.get(owner) ?? owner, String(s?.name ?? ''), raw);
        if (h) out.push(h);
      }
      // Whether each printer has a usable stream already, as the extension
      // answers it to this person.
      await Promise.all(
        [...new Set(out.map((h) => h.printer))].map(async (p) => {
          const r = await fetch(`${mount}/rtsp-sources/${encodeURIComponent(p)}`).catch(() => null);
          const body = r?.ok ? await r.json().catch(() => null) : null;
          for (const h of out) if (h.printer === p) h.assigned = !!body?.assigned;
        }),
      );
      hints = out;
    } catch (e: any) {
      error = String(e?.message ?? e);
    } finally {
      loaded = true;
    }
  }

  // The lines to paste: every host, and one stream for every printer that
  // has exactly one usable RTSP camera and no stream yet.
  const todo = $derived(hints.filter((h) => h.entry && !h.assigned));
  const single = $derived(todo.filter((h) => todo.filter((o) => o.printer === h.printer).length === 1));
  const hostsLine = $derived([...new Set(single.map((h) => h.host!))].join(', '));
  const streamsLine = $derived(single.map((h) => h.entry!).join(', '));
  const several = $derived([...new Set(todo.filter((h) => !single.includes(h)).map((h) => h.printerName))]);

  async function copy(what: string, text: string) {
    try {
      await navigator.clipboard.writeText(text);
      copied = what;
      setTimeout(() => (copied = ''), 2000);
    } catch {
      copied = '';
    }
  }

  $effect(() => {
    void printer;
    load();
  });
</script>

{#if loaded && hints.length > 0}
  <div class="hints">
    {#if hostsLine}
      <p>
        Suggested settings, from the RTSP addresses of the cameras Connect knows. An administrator adds them on the
        extension's settings (Settings, Extensions); where a setting already holds entries, add these after a comma.
      </p>
      <div class="line">
        <span class="key">camera_hosts</span>
        <code>{hostsLine}</code>
        <button onclick={() => copy('hosts', hostsLine)}>{copied === 'hosts' ? 'Copied' : 'Copy'}</button>
      </div>
      <div class="line">
        <span class="key">camera_streams</span>
        <code>{streamsLine}</code>
        <button onclick={() => copy('streams', streamsLine)}>{copied === 'streams' ? 'Copied' : 'Copy'}</button>
      </div>
      <p class="muted small">
        No user name or password goes into these settings: the camera's login is typed on the printer's tab.
      </p>
    {:else if !hints.some((h) => h.problem)}
      <p class="muted small">Every printer with an RTSP camera has its stream assigned.</p>
    {/if}
    {#if several.length > 0}
      <p class="muted small">
        Several RTSP cameras belong to {several.join(', ')}: a printer takes one stream, so pick one of the entries
        below for camera_streams.
      </p>
    {/if}
    {#if !printer || hints.some((h) => h.problem) || several.length > 0}
      <table>
        <thead><tr><th>Printer</th><th>Camera</th><th>Entry</th></tr></thead>
        <tbody>
          {#each hints as h}
            <tr>
              <td>{h.printerName}</td>
              <td>{h.camera}</td>
              <td>
                {#if h.entry}
                  <code>{h.entry}</code>{#if h.assigned}<span class="muted"> (a stream is assigned)</span>{/if}
                {:else}
                  <span class="err">Not suggested: {h.problem}.</span>
                {/if}
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
  </div>
{:else if loaded && !printer && !error}
  <p class="muted small">
    No camera Connect knows has an RTSP address that you may see. Write the entries by hand, as shown above.
  </p>
{/if}

<style>
  .hints {
    display: flex;
    flex-direction: column;
    gap: 0.4rem;
    font-size: 0.875rem;
  }
  .line {
    display: flex;
    gap: 0.6rem;
    align-items: center;
    flex-wrap: wrap;
  }
  .key {
    min-width: 8rem;
    font-weight: 600;
  }
  code {
    word-break: break-all;
  }
  table {
    border-collapse: collapse;
    font-size: 0.8rem;
  }
  th,
  td {
    text-align: left;
    padding: 0.2rem 0.6rem 0.2rem 0;
    vertical-align: top;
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
  p {
    margin: 0;
  }
</style>
