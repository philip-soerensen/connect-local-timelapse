// A minimal MP4 (ISO BMFF) writer for one video track, enough for the
// timelapse the tab encodes: ftyp, then moov (so a player can start before
// the whole file arrived), then one mdat holding every sample in decode
// order. H.264 ('avc1' with the encoder's avcC) and VP9 ('vp09' with a vpcC
// built from the codec string) are written. Nothing here decodes anything;
// it only lays out bytes the browser's encoder produced.

export interface Sample {
  data: Uint8Array;
  /** Presentation time in microseconds, as the encoder stamped it. */
  timestamp: number;
  key: boolean;
}

export interface Track {
  kind: 'avc' | 'vp9';
  /** The full codec string, e.g. avc1.640028 or vp09.00.40.08. */
  codec: string;
  width: number;
  height: number;
  fps: number;
  /** The avcC record the encoder answered (H.264 only). */
  description?: Uint8Array;
  samples: Sample[];
}

/** Bytes of one box, built in pieces. */
class Out {
  private parts: Uint8Array[] = [];
  private n = 0;
  u8(v: number) { return this.raw(Uint8Array.of(v & 0xff)); }
  u16(v: number) { return this.raw(Uint8Array.of((v >>> 8) & 0xff, v & 0xff)); }
  u32(v: number) {
    const b = new Uint8Array(4);
    new DataView(b.buffer).setUint32(0, v >>> 0);
    return this.raw(b);
  }
  i32(v: number) {
    const b = new Uint8Array(4);
    new DataView(b.buffer).setInt32(0, v | 0);
    return this.raw(b);
  }
  str(s: string) { return this.raw(new TextEncoder().encode(s)); }
  zeros(n: number) { return this.raw(new Uint8Array(n)); }
  raw(b: Uint8Array) {
    this.parts.push(b);
    this.n += b.length;
    return this;
  }
  bytes(): Uint8Array {
    const out = new Uint8Array(this.n);
    let off = 0;
    for (const p of this.parts) {
      out.set(p, off);
      off += p.length;
    }
    return out;
  }
}

const box = (type: string, ...body: Uint8Array[]): Uint8Array => {
  const o = new Out();
  o.u32(8 + body.reduce((s, b) => s + b.length, 0)).str(type);
  for (const b of body) o.raw(b);
  return o.bytes();
};

const fullBox = (type: string, version: number, flags: number, body: Uint8Array): Uint8Array =>
  box(type, new Out().u8(version).u8(flags >> 16).u16(flags & 0xffff).raw(body).bytes());

const MATRIX = [0x00010000, 0, 0, 0, 0x00010000, 0, 0, 0, 0x40000000];
const matrix = (o: Out) => {
  for (const v of MATRIX) o.u32(v);
  return o;
};

/** The vpcC record of a vp09 codec string (profile.level.bitdepth). */
const vpcC = (codec: string): Uint8Array => {
  const [, profile = '00', level = '40', depth = '08'] = codec.split('.');
  const o = new Out()
    .u8(Number(profile))
    .u8(Number(level))
    .u8((Number(depth) << 4) | (1 << 1) | 0) // 4:2:0 colocated, limited range
    .u8(1) // BT.709 primaries
    .u8(1) // BT.709 transfer
    .u8(1) // BT.709 matrix
    .u16(0); // no codec initialization data
  return fullBox('vpcC', 1, 0, o.bytes());
};

const sampleEntry = (t: Track): Uint8Array => {
  const o = new Out()
    .zeros(6)
    .u16(1) // data reference index
    .zeros(16)
    .u16(t.width)
    .u16(t.height)
    .u32(0x00480000) // 72 dpi
    .u32(0x00480000)
    .u32(0)
    .u16(1) // one frame per sample
    .zeros(32) // compressor name
    .u16(0x0018) // depth
    .u16(0xffff); // pre_defined -1
  if (t.kind === 'avc') {
    if (!t.description) throw new Error('the encoder gave no H.264 configuration');
    return box('avc1', o.bytes(), box('avcC', t.description));
  }
  return box('vp09', o.bytes(), vpcC(t.codec));
};

/**
 * Writes the MP4 file of one track. The samples are in decode order (the
 * order the encoder answered them in); their timestamps place them in time,
 * so a stream with reordered frames gets composition offsets and an edit
 * list that starts the video at its first frame.
 */
export function writeMP4(t: Track): Blob {
  const n = t.samples.length;
  if (n === 0) throw new Error('no frame was encoded');
  // One tick per millisecond of a frame: every frame lasts 1000 ticks.
  const timescale = t.fps * 1000;
  const delta = 1000;
  const pts = t.samples.map((s) => Math.round((s.timestamp * t.fps) / 1000));
  const offsets = pts.map((p, i) => p - i * delta);
  const minOff = Math.min(...offsets);
  const reordered = offsets.some((o) => o !== 0);
  const mediaDuration = n * delta;
  const movieDuration = Math.round((n * 1000) / t.fps); // movie timescale: ms

  const stts = fullBox('stts', 0, 0, new Out().u32(1).u32(n).u32(delta).bytes());
  let ctts = new Uint8Array(0);
  if (reordered) {
    const o = new Out().u32(n);
    for (const off of offsets) o.u32(1).u32(off - minOff);
    ctts = fullBox('ctts', 0, 0, o.bytes());
  }
  const stsc = fullBox('stsc', 0, 0, new Out().u32(1).u32(1).u32(n).u32(1).bytes());
  const sizes = new Out().u32(0).u32(n);
  for (const s of t.samples) sizes.u32(s.data.length);
  const stsz = fullBox('stsz', 0, 0, sizes.bytes());
  let stss = new Uint8Array(0);
  if (t.samples.some((s) => !s.key)) {
    const keys = t.samples.flatMap((s, i) => (s.key ? [i + 1] : []));
    const o = new Out().u32(keys.length);
    for (const k of keys) o.u32(k);
    stss = fullBox('stss', 0, 0, o.bytes());
  }
  const stsd = fullBox('stsd', 0, 0, new Out().u32(1).raw(sampleEntry(t)).bytes());

  const moovWith = (chunkOffset: number): Uint8Array => {
    const stco = fullBox('stco', 0, 0, new Out().u32(1).u32(chunkOffset).bytes());
    const stbl = box('stbl', stsd, stts, ctts, stss, stsc, stsz, stco);
    const vmhd = fullBox('vmhd', 0, 1, new Out().zeros(8).bytes());
    const dinf = box('dinf', fullBox('dref', 0, 0, new Out().u32(1).raw(fullBox('url ', 0, 1, new Uint8Array(0))).bytes()));
    const minf = box('minf', vmhd, dinf, stbl);
    const hdlr = fullBox('hdlr', 0, 0, new Out().u32(0).str('vide').zeros(12).str('VideoHandler\0').bytes());
    const mdhd = fullBox('mdhd', 0, 0, new Out().u32(0).u32(0).u32(timescale).u32(mediaDuration).u16(0x55c4).u16(0).bytes());
    const mdia = box('mdia', mdhd, hdlr, minf);
    const tkhd = fullBox(
      'tkhd',
      0,
      3, // enabled, in movie
      matrix(new Out().u32(0).u32(0).u32(1).u32(0).u32(movieDuration).zeros(8).u16(0).u16(0).u16(0).u16(0))
        .u32(t.width << 16)
        .u32(t.height << 16)
        .bytes(),
    );
    let edts = new Uint8Array(0);
    if (reordered && minOff < 0) {
      edts = box('edts', fullBox('elst', 0, 0, new Out().u32(1).u32(movieDuration).i32(-minOff).u16(1).u16(0).bytes()));
    }
    const trak = box('trak', tkhd, edts, mdia);
    const mvhd = fullBox(
      'mvhd',
      0,
      0,
      matrix(new Out().u32(0).u32(0).u32(1000).u32(movieDuration).u32(0x00010000).u16(0x0100).zeros(10))
        .zeros(24)
        .u32(2)
        .bytes(),
    );
    return box('moov', mvhd, trak);
  };

  const ftyp = box('ftyp', new Out().str('isom').u32(0x200).str('isom').str('iso2').str(t.kind === 'avc' ? 'avc1' : 'iso6').str('mp41').bytes());
  const mdatBytes = t.samples.reduce((s, x) => s + x.data.length, 0);
  const mdatHeader = new Out().u32(8 + mdatBytes).str('mdat').bytes();
  const moovLen = moovWith(0).length;
  const moov = moovWith(ftyp.length + moovLen + mdatHeader.length);
  const parts: BlobPart[] = [ftyp, moov, mdatHeader];
  for (const s of t.samples) parts.push(s.data as BlobPart);
  return new Blob(parts, { type: 'video/mp4' });
}
