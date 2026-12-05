// Makes the video of one recording in this browser: its frames are read from
// this module's own frames route, drawn onto a canvas, encoded with the
// browser's video encoder (WebCodecs) and laid out as an MP4 file (mp4.ts).
// The server decodes and encodes nothing. keepVideo then sends the file to
// this module's staged route PUT /timelapses/{id}/video, for a person who may
// operate the printer.
//
// Every address is written where it is fetched, `${mount}/timelapses/...`:
// this code talks to this module's mount on the server that served the page
// and to no other host.

import { writeMP4, type Sample, type Track } from './mp4';

/** The most a video made for download only may take. */
const DOWNLOAD_BUDGET = 240 * 1024 * 1024;
/** One module answer carries at most 1 MiB: a frame is read in ranges of this size. */
const RANGE = 512 * 1024;
/** The highest bitrate asked for: under the H.264 Main and High limits of level 4.0 (20 and 25 Mbit/s). */
const MAX_BITRATE = 20_000_000;
/** Frames read ahead of the encoder. */
const READ_AHEAD = 4;
/** The largest picture of a video: the frames are fitted inside it. */
const MAX_W = 1920;
const MAX_H = 1080;

export interface Progress {
  phase: 'reading' | 'encoding' | 'keeping';
  done: number;
  total: number;
}

export interface MakeOptions {
  mount: string;
  id: string;
  frames: number;
  fps: number;
  /** The x264-scale quality setting (video_crf). */
  crf: number;
  /** The most the file may take, in bytes: what the server keeps of this recording, or 0 for a download. */
  maxBytes: number;
  signal: AbortSignal;
  onProgress: (p: Progress) => void;
}

/** Whether this browser can encode video at all. */
export const canEncode = (): boolean =>
  typeof VideoEncoder !== 'undefined' && typeof VideoFrame !== 'undefined' && typeof createImageBitmap !== 'undefined';

const even = (n: number) => Math.max(16, Math.floor(n / 2) * 2);

/** The picture size of the video: the first frame fitted inside 1920 by 1080. */
const fitSize = (w: number, h: number): [number, number] => {
  const scale = Math.min(1, MAX_W / w, MAX_H / h);
  return [even(w * scale), even(h * scale)];
};

/** The H.264 level a picture size and rate need (A.3 of the standard). */
const avcLevel = (w: number, h: number, fps: number): string => {
  const mbs = Math.ceil(w / 16) * Math.ceil(h / 16);
  const rate = mbs * fps;
  if (mbs <= 8192 && rate <= 245760) return '28'; // 4.0
  if (mbs <= 8704 && rate <= 522240) return '2a'; // 4.2
  if (mbs <= 22080 && rate <= 589824) return '32'; // 5.0
  return '33'; // 5.1
};

/** The VP9 level a picture size and rate need. */
const vp9Level = (w: number, h: number, fps: number): string => {
  const rate = w * h * fps;
  if (rate <= 83558400) return '40';
  if (rate <= 160432128) return '41';
  return '51';
};

/**
 * The bitrate of the video: about 0.1 bit a pixel at quality 23, doubling
 * every 6 steps better as x264's CRF scale does, and never so high that the
 * whole video passes the size the module keeps.
 */
const bitrateFor = (w: number, h: number, fps: number, crf: number, frames: number, maxBytes: number): number => {
  const bpp = 0.1 * Math.pow(2, (23 - crf) / 6);
  const wanted = w * h * fps * bpp;
  const seconds = Math.max(frames / fps, 1);
  // A tenth is kept back: the encoder's bitrate is a target, not a bound.
  const budget = ((maxBytes > 0 ? maxBytes : DOWNLOAD_BUDGET) * 0.9 * 8) / seconds;
  return Math.round(Math.max(100_000, Math.min(wanted, budget, MAX_BITRATE)));
};

/** The first encoder configuration this browser supports: H.264, then VP9. */
async function pickConfig(w: number, h: number, fps: number, bitrate: number): Promise<{ config: VideoEncoderConfig; kind: Track['kind'] }> {
  const level = avcLevel(w, h, fps);
  const base = { width: w, height: h, bitrate, framerate: fps, latencyMode: 'quality' as const };
  const candidates: { config: VideoEncoderConfig; kind: Track['kind'] }[] = [
    ...['64', '4d', '42'].map((profile) => ({
      kind: 'avc' as const,
      config: { ...base, codec: `avc1.${profile}00${level}`, avc: { format: 'avc' as const } },
    })),
    { kind: 'vp9', config: { ...base, codec: `vp09.00.${vp9Level(w, h, fps)}.08` } },
  ];
  for (const c of candidates) {
    try {
      const answer = await VideoEncoder.isConfigSupported(c.config);
      if (answer.supported) return c;
    } catch {
      // A configuration the browser cannot even parse is not supported.
    }
  }
  throw new Error('this browser has no H.264 or VP9 video encoder');
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

/**
 * Reads one frame of the recording as a decoded picture, or null when it is
 * missing. One module answer carries at most 1 MiB, and the frames route
 * answers a larger file only in ranges, so every frame is read in ranges of
 * RANGE bytes.
 */
async function readFrame(mount: string, id: string, n: number, signal: AbortSignal): Promise<ImageBitmap | null> {
  const name = String(n).padStart(9, '0') + '.jpg';
  const parts: BlobPart[] = [];
  let off = 0;
  let total = Infinity;
  while (off < total) {
    const r = await fetch(`${mount}/timelapses/${encodeURIComponent(id)}/frames/${name}`, {
      headers: { Range: `bytes=${off}-${off + RANGE - 1}` },
      signal,
    });
    if (r.status === 404) return null;
    if (r.status === 200) {
      // The whole file in one answer.
      parts.push(await r.blob());
      break;
    }
    if (r.status !== 206) throw new Error(`frame ${n}: ${r.status}`);
    const range = /^bytes (\d+)-(\d+)\/(\d+)$/.exec(r.headers.get('content-range') ?? '');
    if (!range || Number(range[1]) !== off) throw new Error(`frame ${n}: the server sent another range`);
    total = Number(range[3]);
    parts.push(await r.blob());
    off = Number(range[2]) + 1;
  }
  return createImageBitmap(new Blob(parts, { type: 'image/jpeg' }));
}

/**
 * Makes the MP4 of one recording. The frames are read a few ahead of the
 * encoder, drawn fitted (with black bars) into a canvas of the first frame's
 * size, and encoded at the printer's frame rate with a keyframe every two
 * seconds. A missing frame is skipped.
 */
export async function makeVideo(o: MakeOptions): Promise<Blob> {
  if (!canEncode()) throw new Error('this browser cannot encode video (it has no WebCodecs)');
  if (o.frames <= 0) throw new Error('the recording has no frames');
  const fps = Math.max(1, Math.min(120, Math.round(o.fps)));
  o.onProgress({ phase: 'reading', done: 0, total: o.frames });

  // Frames are read in order, READ_AHEAD at a time.
  const pending = new Map<number, Promise<ImageBitmap | null>>();
  const want = (n: number) => {
    if (n <= o.frames && !pending.has(n)) pending.set(n, readFrame(o.mount, o.id, n, o.signal));
  };
  const take = async (n: number) => {
    for (let k = n; k < n + READ_AHEAD; k++) want(k);
    const got = await pending.get(n)!;
    pending.delete(n);
    return got;
  };

  // The first frame that exists sets the picture size.
  let first: ImageBitmap | null = null;
  let n = 1;
  while (!first && n <= o.frames) first = await take(n++);
  if (!first) throw new Error('none of the recording\'s frames could be read');
  const [w, h] = fitSize(first.width, first.height);
  const bitrate = bitrateFor(w, h, fps, o.crf, o.frames, o.maxBytes);
  const { config, kind } = await pickConfig(w, h, fps, bitrate);

  const canvas = document.createElement('canvas');
  canvas.width = w;
  canvas.height = h;
  const g = canvas.getContext('2d');
  if (!g) throw new Error('this browser gave no canvas to draw the frames on');

  const samples: Sample[] = [];
  let description: Uint8Array | undefined;
  let failure: unknown = null;
  const encoder = new VideoEncoder({
    output: (chunk, meta) => {
      const data = new Uint8Array(chunk.byteLength);
      chunk.copyTo(data);
      samples.push({ data, timestamp: chunk.timestamp, key: chunk.type === 'key' });
      const d = meta?.decoderConfig?.description;
      if (d && !description) {
        description = d instanceof ArrayBuffer ? new Uint8Array(d.slice(0)) : new Uint8Array(d.buffer.slice(d.byteOffset, d.byteOffset + d.byteLength));
      }
    },
    error: (e) => {
      failure = e;
    },
  });
  encoder.configure(config);

  const frameUs = 1_000_000 / fps;
  const keyEvery = fps * 2;
  let out = 0;
  let bitmap: ImageBitmap | null = first;
  try {
    for (;;) {
      if (o.signal.aborted) throw new DOMException('cancelled', 'AbortError');
      if (failure) throw failure;
      if (bitmap) {
        const scale = Math.min(w / bitmap.width, h / bitmap.height);
        const dw = bitmap.width * scale;
        const dh = bitmap.height * scale;
        g.fillStyle = '#000';
        g.fillRect(0, 0, w, h);
        g.drawImage(bitmap, (w - dw) / 2, (h - dh) / 2, dw, dh);
        bitmap.close();
        const frame = new VideoFrame(canvas, { timestamp: Math.round(out * frameUs), duration: Math.round(frameUs) });
        encoder.encode(frame, { keyFrame: out % keyEvery === 0 });
        frame.close();
        out++;
        // Hold the reading back while the encoder has work queued.
        while (encoder.encodeQueueSize > 4 && !failure) await sleep(5);
      }
      o.onProgress({ phase: 'encoding', done: n - 1, total: o.frames });
      if (n > o.frames) break;
      bitmap = await take(n++);
    }
    await encoder.flush();
    if (failure) throw failure;
  } finally {
    for (const p of pending.values()) p.then((b) => b?.close(), () => {});
    if (encoder.state !== 'closed') encoder.close();
  }
  return writeMP4({ kind, codec: config.codec, width: w, height: h, fps, description, samples });
}

/**
 * Sends a video to this module, which keeps it as the recording's video if
 * it reads as the MP4 file this tab writes. The route is staged: the server
 * writes the body to disk, up to the limit its administrator approved, so the
 * whole file goes in one request.
 */
export async function keepVideo(mount: string, id: string, video: Blob, signal: AbortSignal): Promise<void> {
  const r = await fetch(`${mount}/timelapses/${encodeURIComponent(id)}/video`, {
    method: 'PUT',
    headers: { 'content-type': 'video/mp4' },
    body: video,
    signal,
  });
  if (!r.ok) throw new Error(`${r.status}: ${(await r.text()).slice(0, 200)}`);
}
