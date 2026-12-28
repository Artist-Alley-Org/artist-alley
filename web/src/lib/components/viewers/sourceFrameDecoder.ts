// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Exact original-video frame decode (#729, prerequisite for #1836).
//
// Decodes ONE frame of an asset's ORIGINAL video, identified by its
// source frame ordinal, and proves the decoded sample is that frame before
// handing it over. It exists because the normal player cannot: the
// HTMLMediaElement's currentTime is a time, not a frame, and seeking it to
// a frame's midpoint was measured to show the wrong frame 1 time in 12.
//
// What it is, and is not:
//   * A standalone module, loaded only by an explicit caller (dynamic
//     `import()`); it imports Mediabunny lazily inside `openSourceFrameDecoder`,
//     so nothing in normal viewing loads either.
//   * Container demux and decode are Mediabunny 1.66.8 (MPL-2.0, unmodified,
//     https://github.com/Vanilagy/mediabunny) over the browser's native
//     WebCodecs VideoDecoder. No WebAssembly, no hand-written parser.
//   * No playback, no UI, no fallback. When exactness cannot be proven the
//     call rejects with `ExactFrameUnavailable`; it never presents a
//     neighbouring frame as exact, and never falls back to a full download.
//
// Inputs (all required, nothing synthesised):
//   * `assetId`: the asset whose original is read through the existing
//     authorized content route, GET /api/v1/assets/{id}/file.
//   * `expectedFileHash`: the asset's current file hash (lowercase hex).
//   * `timing`: the review-timing-v1 document (strict version 1, basis
//     "original", provenance "source_frame_pts"), whose source_file_hash
//     must equal `expectedFileHash`. Its frame grid is the only source of
//     frame times; nothing comes from HLS, duration or an assumed rate.
//
// Units:
//   * Frame ordinals are 0-based integers in presentation order:
//     0 <= ordinal < timing.frame_count.
//   * Frame k starts at  (first_pts + k * P) * time_base  seconds, where
//     P = (time_base.den * frame_rate.den) / (time_base.num * frame_rate.num)
//     is the frame period in time_base ticks.
//
// Exactness. The track's first presentation timestamp must equal the
// document's first frame time (so an edit list or shifted timeline is
// refused). A frame is requested at the MIDPOINT of its interval, and the
// returned sample's timestamp must round to the requested ordinal within a
// tolerance of 1.5 timestamp ticks (at least 1 µs, the decoder's clock),
// which must itself be under a quarter of a frame, or the request is
// refused.
//
// Source identity. Every 206 (the probe included) must carry
// `Repr-Digest: sha-256=:<base64>:` (RFC 9530) equal to the digest named by
// the timing document's source_file_hash, and no Content-Encoding. The
// server renders that header from the stored hash of the original it is
// serving, so this binds each response to the exact upload the timing
// describes, even if the asset is replaced between requests. It is a
// binding to the server's immutable original identity, not a separate
// cryptographic check of each partial body. A missing (older server, or a
// proxy that stripped it), malformed or different digest, or any content
// coding, is refused as "source_identity" before the body is read.
//
// Tracks. Exactly one video track is required: a v1 timing document does
// not say which stream it measured, so a file with several video tracks is
// refused ("unsupported") rather than decoded from a guessed one.
//
// Containers. MP4 only for now: it is the container whose frame identity
// (timing and pixels) is proven. Others can be added with that evidence.
//
// Byte reads. Every read is one same-origin `GET` with a single `Range`,
// no redirects, no cache, and must answer 206 with exactly the requested
// `Content-Range`, the same strong ETag and total size as the opening
// `bytes=0-0` probe, and exactly the requested length. Anything else is
// cancelled before its body is read and the decoder is refused. Bytes,
// requests and Mediabunny's in-memory cache are bounded: each read
// RESERVES its length synchronously before it is sent, so overlapping
// reads can never take the total past `maxBytes`. `dispose()` (or the
// caller's AbortSignal) aborts everything in flight. Any source failure
// is terminal: the decoder refuses every later frame, even if the library
// would recover.
//
// Lifetime. Opening checks the lifetime after each await (the probe, the
// library import) before it acquires the Mediabunny Input, and every
// acquired Input is disposed exactly once, whichever way opening ends.
//
// Ownership. `frameAt` resolves to a `SourceFrame` the CALLER owns and
// must `close()`. `drawFrame` paints and closes internally. Requests are
// served one at a time and the latest one wins: a request superseded by a
// newer one, aborted, or outliving `dispose()` closes its sample and
// rejects (reason "superseded" / "aborted" / "disposed"), so a stale
// request can never publish pixels.

import type { VideoSample } from 'mediabunny';

export interface Rational {
  num: number;
  den: number;
}

/** The review-timing-v1 document (app/internal/preview/video_timing.go). */
export interface ReviewTimingV1 {
  version: 1;
  source_file_hash: string;
  basis: 'original';
  provenance: 'source_frame_pts';
  frame_rate: Rational;
  frame_count: number;
  time_base: Rational;
  first_pts: number;
}

export type ExactFrameReason =
  | 'invalid_input' // assetId, hash, ordinal or options malformed
  | 'invalid_timing' // timing document fails validation
  | 'hash_mismatch' // timing names other bytes than expectedFileHash
  | 'unsupported' // no WebCodecs, no video track, or the browser cannot decode it
  | 'http' // a response was not the exact 206 range expected
  | 'source_identity' // a response is not bound to the expected original (Repr-Digest)
  | 'validator_changed' // ETag or total size changed after opening
  | 'budget' // byte, request or range budget exceeded
  | 'timeline_mismatch' // demuxed first timestamp differs from the document
  | 'out_of_range' // ordinal outside [0, frame_count)
  | 'inaccurate_sample' // decoder returned no sample or another frame
  | 'superseded' // a newer request replaced this one
  | 'aborted' // the caller's signal aborted
  | 'disposed'; // the decoder was disposed

/** Every refusal. `reason` is stable; `message` is diagnostic only. */
export class ExactFrameUnavailable extends Error {
  readonly reason: ExactFrameReason;
  constructor(reason: ExactFrameReason, message?: string) {
    super(message ? `${reason}: ${message}` : reason);
    this.name = 'ExactFrameUnavailable';
    this.reason = reason;
  }
}

export interface SourceFrameDecoderOptions {
  assetId: string;
  expectedFileHash: string;
  timing: unknown;
  /** Aborting it disposes the decoder. */
  signal?: AbortSignal;
  /** Total bytes the decoder may read over its life. Default 64 MiB. */
  maxBytes?: number;
  /** Total range requests over its life. Default 512. */
  maxRequests?: number;
  /** Largest single range. Default 16 MiB. */
  maxRangeBytes?: number;
  /** Mediabunny's in-memory byte cache. Default 4 MiB. */
  cacheBytes?: number;
}

/** A decoded frame owned by the caller, who must `close()` it. */
export interface SourceFrame {
  readonly ordinal: number;
  /** Presentation time of the frame, in seconds. */
  readonly timestamp: number;
  readonly width: number;
  readonly height: number;
  /** The decoded sample (Mediabunny VideoSample). Valid until `close()`. */
  readonly sample: VideoSample;
  close(): void;
}

export interface SourceFrameDecoderStats {
  requests: number;
  bytes: number;
}

export interface SourceFrameDecoder {
  readonly frameCount: number;
  readonly frameRate: Rational;
  /** Byte and request totals so far (including the opening probe). */
  readonly stats: SourceFrameDecoderStats;
  frameAt(ordinal: number, opts?: { signal?: AbortSignal }): Promise<SourceFrame>;
  /** Decode, paint into the context at (dx, dy, dw, dh), close. */
  drawFrame(
    ordinal: number,
    ctx: CanvasRenderingContext2D | OffscreenCanvasRenderingContext2D,
    opts?: { signal?: AbortSignal; dx?: number; dy?: number; dw?: number; dh?: number },
  ): Promise<{ ordinal: number; timestamp: number }>;
  dispose(): void;
}

const HASH_RE = /^[0-9a-f]{64}$/;
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const CONTENT_RANGE_RE = /^bytes (\d+)-(\d+)\/(\d+)$/;
const MiB = 1024 * 1024;

function isPosSafeInt(v: unknown): v is number {
  return typeof v === 'number' && Number.isSafeInteger(v) && v > 0;
}

function isRational(v: unknown): v is Rational {
  if (typeof v !== 'object' || v === null) return false;
  const r = v as Record<string, unknown>;
  return isPosSafeInt(r.num) && isPosSafeInt(r.den);
}

/** Strict review-timing-v1 validation; no coercion of any field. */
export function validateReviewTiming(doc: unknown, expectedFileHash: string): ReviewTimingV1 {
  if (typeof expectedFileHash !== 'string' || !HASH_RE.test(expectedFileHash)) {
    throw new ExactFrameUnavailable('invalid_input', 'expected file hash');
  }
  if (typeof doc !== 'object' || doc === null || Array.isArray(doc)) {
    throw new ExactFrameUnavailable('invalid_timing', 'not an object');
  }
  const d = doc as Record<string, unknown>;
  if (d.version !== 1) throw new ExactFrameUnavailable('invalid_timing', 'version');
  if (d.basis !== 'original') throw new ExactFrameUnavailable('invalid_timing', 'basis');
  if (d.provenance !== 'source_frame_pts') throw new ExactFrameUnavailable('invalid_timing', 'provenance');
  if (typeof d.source_file_hash !== 'string' || !HASH_RE.test(d.source_file_hash)) {
    throw new ExactFrameUnavailable('invalid_timing', 'source_file_hash');
  }
  if (!isRational(d.frame_rate)) throw new ExactFrameUnavailable('invalid_timing', 'frame_rate');
  if (!isRational(d.time_base)) throw new ExactFrameUnavailable('invalid_timing', 'time_base');
  if (!isPosSafeInt(d.frame_count)) throw new ExactFrameUnavailable('invalid_timing', 'frame_count');
  if (typeof d.first_pts !== 'number' || !Number.isSafeInteger(d.first_pts)) {
    throw new ExactFrameUnavailable('invalid_timing', 'first_pts');
  }
  if (d.source_file_hash !== expectedFileHash) throw new ExactFrameUnavailable('hash_mismatch');
  const t = d as unknown as ReviewTimingV1;
  // The last frame's pts must stay a safe integer on the proven grid.
  const ticksNum = t.time_base.den * t.frame_rate.den;
  const ticksDen = t.time_base.num * t.frame_rate.num;
  if (!Number.isSafeInteger(ticksNum) || !Number.isSafeInteger(ticksDen)) {
    throw new ExactFrameUnavailable('invalid_timing', 'period overflow');
  }
  const lastPts = t.first_pts + ((t.frame_count - 1) * ticksNum) / ticksDen;
  if (!Number.isFinite(lastPts) || !Number.isSafeInteger(Math.round(lastPts))) {
    throw new ExactFrameUnavailable('invalid_timing', 'last pts');
  }
  return t;
}

/** Frame geometry derived from the timing document, in seconds. */
function frameGrid(t: ReviewTimingV1) {
  const tick = t.time_base.num / t.time_base.den; // seconds per tick
  const period = t.frame_rate.den / t.frame_rate.num; // seconds per frame
  const start = t.first_pts * tick; // first frame time
  // Tolerance: 1.5 ticks of timestamp quantization, at least 1 µs (the
  // decoder's clock), and it must be well under half a frame.
  const tol = Math.max(1.5 * tick, 1e-6);
  if (!(tol < period / 4)) throw new ExactFrameUnavailable('invalid_timing', 'tolerance not below a quarter frame');
  return { tick, period, start, tol };
}

/** The canonical RFC 9530 Repr-Digest for a lowercase sha-256 hex hash. */
export function reprDigestFor(hexHash: string): string {
  if (!HASH_RE.test(hexHash)) throw new ExactFrameUnavailable('invalid_input', 'hash');
  let bin = '';
  for (let i = 0; i < 64; i += 2) bin += String.fromCharCode(parseInt(hexHash.slice(i, i + 2), 16));
  return `sha-256=:${btoa(bin)}:`;
}

/** The single-range HTTP source for /api/v1/assets/{id}/file. */
function createRangeSource(
  url: string,
  lifetime: AbortController,
  limits: { maxBytes: number; maxRequests: number; maxRangeBytes: number },
  expectedDigest: string,
) {
  const stats: SourceFrameDecoderStats = { requests: 0, bytes: 0 };
  // Bytes promised to reads that were sent (completed or in flight). Never
  // refunded: a conservative cap that overlapping reads cannot overrun.
  let reserved = 0;
  let etag = '';
  let total = -1;
  let failure: ExactFrameUnavailable | null = null;

  function fail(e: ExactFrameUnavailable): never {
    if (!failure) failure = e;
    throw failure;
  }

  async function rangeGet(start: number, endInclusive: number): Promise<Uint8Array> {
    if (failure) throw failure;
    if (lifetime.signal.aborted) fail(new ExactFrameUnavailable('disposed'));
    const len = endInclusive - start + 1;
    if (len > limits.maxRangeBytes) fail(new ExactFrameUnavailable('budget', `range of ${len} bytes`));
    if (stats.requests + 1 > limits.maxRequests) fail(new ExactFrameUnavailable('budget', 'requests'));
    if (reserved + len > limits.maxBytes) fail(new ExactFrameUnavailable('budget', 'bytes'));
    // Reserve synchronously, before the first await, so a concurrent read
    // sees this one's bytes.
    reserved += len;
    stats.requests++;
    let res: Response | undefined;
    try {
      res = await fetch(url, {
        method: 'GET',
        headers: { Range: `bytes=${start}-${endInclusive}` },
        credentials: 'same-origin',
        redirect: 'error',
        cache: 'no-store',
        signal: lifetime.signal,
      });
    } catch (e) {
      if (lifetime.signal.aborted) fail(new ExactFrameUnavailable('disposed'));
      fail(new ExactFrameUnavailable('http', e instanceof Error ? e.message : String(e)));
    }
    if (!res) fail(new ExactFrameUnavailable('http', 'no response'));
    // Everything about the response is checked BEFORE its body is read.
    const cr = CONTENT_RANGE_RE.exec(res.headers.get('Content-Range') ?? '');
    const tag = res.headers.get('ETag') ?? '';
    const clen = res.headers.get('Content-Length');
    // Source identity first: the response must name the expected original
    // (canonical shape only) and carry no content coding.
    const digest = res.headers.get('Repr-Digest');
    const coding = res.headers.get('Content-Encoding');
    const identity =
      res.status !== 206 ? ''
      : coding !== null && coding.trim().toLowerCase() !== 'identity' ? `Content-Encoding ${coding}`
      : digest === null ? 'no Repr-Digest'
      : digest.trim() !== expectedDigest ? 'Repr-Digest does not name the expected original'
      : '';
    if (identity) {
      void res.body?.cancel().catch(() => undefined);
      fail(new ExactFrameUnavailable('source_identity', identity));
    }
    const why =
      res.status !== 206 ? `status ${res.status}`
      : res.type !== 'basic' || res.redirected ? 'not same-origin'
      : !cr ? 'Content-Range'
      : Number(cr[1]) !== start || Number(cr[2]) !== endInclusive ? 'Content-Range mismatch'
      : !/^"[^"]*"$/.test(tag) ? 'ETag not strong'
      : clen !== null && clen !== String(len) ? 'Content-Length'
      : '';
    if (why) {
      void res.body?.cancel().catch(() => undefined);
      fail(new ExactFrameUnavailable('http', why));
    }
    const sizeNow = Number((cr as RegExpExecArray)[3]);
    if (total === -1) {
      if (!Number.isSafeInteger(sizeNow) || sizeNow <= 0) {
        void res.body?.cancel().catch(() => undefined);
        fail(new ExactFrameUnavailable('http', 'size'));
      }
      total = sizeNow;
      etag = tag;
    } else if (tag !== etag || sizeNow !== total) {
      void res.body?.cancel().catch(() => undefined);
      fail(new ExactFrameUnavailable('validator_changed'));
    }
    // Read exactly `len` bytes, never more.
    const out = new Uint8Array(len);
    let got = 0;
    const reader = res.body?.getReader();
    if (!reader) fail(new ExactFrameUnavailable('http', 'no body'));
    try {
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        if (got + value.byteLength > len) {
          void reader.cancel().catch(() => undefined);
          fail(new ExactFrameUnavailable('http', 'body longer than range'));
        }
        out.set(value, got);
        got += value.byteLength;
      }
    } catch (e) {
      if (e instanceof ExactFrameUnavailable) throw e;
      if (lifetime.signal.aborted) fail(new ExactFrameUnavailable('disposed'));
      fail(new ExactFrameUnavailable('http', e instanceof Error ? e.message : String(e)));
    }
    if (got !== len) fail(new ExactFrameUnavailable('http', 'short body'));
    stats.bytes += len;
    return out;
  }

  return {
    stats,
    get failure() {
      return failure;
    },
    /** The opening probe: establishes size and ETag. */
    async open(): Promise<number> {
      await rangeGet(0, 0);
      return total;
    },
    read: (start: number, end: number) => rangeGet(start, end - 1),
  };
}

/**
 * Open a decoder for one asset's original video. Resolves only once the
 * timing is valid, the original answers ranges, the browser can decode the
 * track and the demuxed timeline matches the document; otherwise rejects
 * with ExactFrameUnavailable. Nothing is fetched before this is called.
 */
export async function openSourceFrameDecoder(opts: SourceFrameDecoderOptions): Promise<SourceFrameDecoder> {
  if (typeof opts !== 'object' || opts === null) throw new ExactFrameUnavailable('invalid_input');
  if (typeof opts.assetId !== 'string' || !UUID_RE.test(opts.assetId)) {
    throw new ExactFrameUnavailable('invalid_input', 'assetId');
  }
  const limit = (v: unknown, def: number, name: string) => {
    if (v === undefined) return def;
    if (!isPosSafeInt(v)) throw new ExactFrameUnavailable('invalid_input', name);
    return v;
  };
  const maxBytes = limit(opts.maxBytes, 64 * MiB, 'maxBytes');
  const maxRequests = limit(opts.maxRequests, 512, 'maxRequests');
  const maxRangeBytes = limit(opts.maxRangeBytes, 16 * MiB, 'maxRangeBytes');
  const cacheBytes = limit(opts.cacheBytes, 4 * MiB, 'cacheBytes');
  const timing = validateReviewTiming(opts.timing, opts.expectedFileHash);
  const grid = frameGrid(timing);
  if (typeof VideoDecoder !== 'function') throw new ExactFrameUnavailable('unsupported', 'no WebCodecs');

  const lifetime = new AbortController();
  let disposed = false;
  const onCallerAbort = () => decoder.dispose();
  if (opts.signal?.aborted) throw new ExactFrameUnavailable('aborted');

  const url = `/api/v1/assets/${opts.assetId.toLowerCase()}/file`;
  const source = createRangeSource(url, lifetime, { maxBytes, maxRequests, maxRangeBytes }, reprDigestFor(timing.source_file_hash));
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  let input: any = null;
  let sink: { getSample(t: number): Promise<VideoSample | null> } | null = null;
  /** Dispose the acquired Input exactly once. */
  const releaseInput = () => {
    const i = input;
    input = null;
    if (i) {
      try { i.dispose(); } catch { /* already gone */ }
    }
  };
  /** Throw if the decoder's life ended while opening was awaiting. */
  const live = () => {
    if (opts.signal?.aborted) throw new ExactFrameUnavailable('aborted');
    if (disposed || lifetime.signal.aborted) throw new ExactFrameUnavailable('disposed');
    if (source.failure) throw source.failure;
  };

  // Requests run one at a time; the latest one wins.
  let generation = 0;
  let queue: Promise<unknown> = Promise.resolve();

  const decoder: SourceFrameDecoder = {
    frameCount: timing.frame_count,
    frameRate: { ...timing.frame_rate },
    get stats() {
      return { ...source.stats };
    },
    frameAt,
    drawFrame,
    dispose() {
      if (disposed) return;
      disposed = true;
      generation++;
      lifetime.abort();
      opts.signal?.removeEventListener('abort', onCallerAbort);
      releaseInput();
      sink = null;
    },
  };
  opts.signal?.addEventListener('abort', onCallerAbort, { once: true });

  try {
    const size = await source.open();
    live();
    const mb = await import('mediabunny');
    live(); // before acquiring anything
    input = new mb.Input({
      formats: [mb.MP4],
      source: new mb.CustomSource({
        getSize: () => size,
        read: (start: number, end: number) => source.read(start, end),
        maxCacheSize: cacheBytes,
        prefetchProfile: 'none',
        handleUnhandledError: () => undefined,
      }),
    });
    // The v1 timing document describes the source's video stream without
    // naming it (the server probes the first video stream). Only an
    // unambiguous file, exactly one video track, can be matched to it, and
    // that track is decoded directly; no ranking picks among several.
    const tracks = await input.getVideoTracks();
    live();
    if (!Array.isArray(tracks) || tracks.length === 0) throw new ExactFrameUnavailable('unsupported', 'no video track');
    if (tracks.length > 1) throw new ExactFrameUnavailable('unsupported', `${tracks.length} video tracks; the timing names none`);
    const track = tracks[0];
    const decodable = await track.canDecode();
    live();
    if (!decodable) throw new ExactFrameUnavailable('unsupported', `cannot decode ${track.codec ?? 'unknown codec'}`);
    const first = await track.getFirstTimestamp();
    live();
    if (typeof first !== 'number' || !Number.isFinite(first) || Math.abs(first - grid.start) > grid.tol) {
      throw new ExactFrameUnavailable('timeline_mismatch', `first timestamp ${first} s, document ${grid.start} s`);
    }
    live();
    sink = new mb.VideoSampleSink(track);
    return decoder;
  } catch (e) {
    const err = toUnavailable(e, source.failure, opts.signal);
    decoder.dispose(); // disposes the Input, if one was acquired, once
    throw err;
  }

  // A real refusal (http, validator, budget, timing, decode...) always wins
  // over cancellation; only cancellation's own consequences (the source's
  // 'disposed'/'aborted', an AbortError, or an anonymous error after the
  // lifetime ended) are reported as cancellation.
  function toUnavailable(e: unknown, sourceFailure: ExactFrameUnavailable | null, signal?: AbortSignal): ExactFrameUnavailable {
    const isCancel = (x: ExactFrameUnavailable | null) => !!x && (x.reason === 'disposed' || x.reason === 'aborted');
    const own = e instanceof ExactFrameUnavailable ? e : null;
    if (own && !isCancel(own)) return own;
    if (sourceFailure && !isCancel(sourceFailure)) return sourceFailure;
    const cancelled = signal?.aborted || disposed || lifetime.signal.aborted;
    const abortError = typeof DOMException !== 'undefined' && e instanceof DOMException && e.name === 'AbortError';
    if (cancelled || own || isCancel(sourceFailure) || abortError) {
      return new ExactFrameUnavailable(signal?.aborted ? 'aborted' : 'disposed');
    }
    return new ExactFrameUnavailable('unsupported', e instanceof Error ? e.message : String(e));
  }

  async function decodeExact(ordinal: number, myGen: number, signal?: AbortSignal): Promise<SourceFrame> {
    const stale = (): ExactFrameReason | null =>
      disposed ? 'disposed' : signal?.aborted ? 'aborted' : myGen !== generation ? 'superseded' : null;
    const before = stale();
    if (before) throw new ExactFrameUnavailable(before);
    if (source.failure) throw source.failure; // terminal
    if (!sink) throw new ExactFrameUnavailable('disposed');
    const target = grid.start + ordinal * grid.period;
    let sample: VideoSample | null = null;
    try {
      sample = await sink.getSample(target + grid.period / 2);
    } catch (e) {
      throw toUnavailable(e, source.failure, signal);
    }
    const after = stale();
    if (after) {
      sample?.close();
      throw new ExactFrameUnavailable(after);
    }
    if (source.failure) {
      // A read failed while decoding: never present what the library made of it.
      sample?.close();
      throw source.failure;
    }
    if (!sample) throw new ExactFrameUnavailable('inaccurate_sample', 'no sample');
    const ts = sample.timestamp;
    const k = (ts - grid.start) / grid.period;
    const nearest = Math.round(k);
    if (!Number.isFinite(ts) || nearest !== ordinal || Math.abs(ts - target) > grid.tol) {
      sample.close();
      throw new ExactFrameUnavailable('inaccurate_sample', `wanted frame ${ordinal} at ${target} s, got ${ts} s`);
    }
    const s = sample;
    let closed = false;
    return {
      ordinal,
      timestamp: ts,
      width: s.displayWidth,
      height: s.displayHeight,
      sample: s,
      close() {
        if (closed) return;
        closed = true;
        s.close();
      },
    };
  }

  function enqueue<T>(run: (myGen: number) => Promise<T>): Promise<T> {
    const myGen = ++generation;
    const p = queue.then(() => run(myGen));
    queue = p.catch(() => undefined);
    return p;
  }

  function checkOrdinal(ordinal: unknown): asserts ordinal is number {
    if (typeof ordinal !== 'number' || !Number.isSafeInteger(ordinal)) {
      throw new ExactFrameUnavailable('invalid_input', 'ordinal');
    }
    if (ordinal < 0 || ordinal >= timing.frame_count) throw new ExactFrameUnavailable('out_of_range');
  }

  function frameAt(ordinal: number, o?: { signal?: AbortSignal }): Promise<SourceFrame> {
    try {
      checkOrdinal(ordinal);
    } catch (e) {
      return Promise.reject(e);
    }
    if (disposed) return Promise.reject(new ExactFrameUnavailable('disposed'));
    return enqueue((g) => decodeExact(ordinal, g, o?.signal));
  }

  function drawFrame(
    ordinal: number,
    ctx: CanvasRenderingContext2D | OffscreenCanvasRenderingContext2D,
    o?: { signal?: AbortSignal; dx?: number; dy?: number; dw?: number; dh?: number },
  ): Promise<{ ordinal: number; timestamp: number }> {
    try {
      checkOrdinal(ordinal);
    } catch (e) {
      return Promise.reject(e);
    }
    if (disposed) return Promise.reject(new ExactFrameUnavailable('disposed'));
    return enqueue(async (g) => {
      const f = await decodeExact(ordinal, g, o?.signal);
      try {
        // Last check before pixels land: a newer request wins.
        if (disposed || o?.signal?.aborted || g !== generation) {
          throw new ExactFrameUnavailable(disposed ? 'disposed' : o?.signal?.aborted ? 'aborted' : 'superseded');
        }
        const dx = o?.dx ?? 0;
        const dy = o?.dy ?? 0;
        f.sample.draw(ctx, dx, dy, o?.dw ?? f.width, o?.dh ?? f.height);
        return { ordinal: f.ordinal, timestamp: f.timestamp };
      } finally {
        f.close();
      }
    });
  }
}
