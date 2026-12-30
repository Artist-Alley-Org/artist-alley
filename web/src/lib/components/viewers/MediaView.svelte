<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts" module>
  // Exact review sessions are numbered across every MediaView mount, so a
  // session number held by a pointer scrub never names a session of
  // another mount (#1836).
  let reviewSessionSeq = 0;
</script>

<script lang="ts">
  // MediaView — unified body for video AND audio.
  //
  // The same shell-integrated transport drives both (play / pause /
  // seek / step / setRate, installed onto the controller exactly as
  // VideoView used to). The only thing that diverges is the visual
  // surface:
  //
  //   video  →  <video> element renders frames + (for audio in MP4/
  //             MOV containers) plays the audio track natively.
  //   audio  →  <audio> element does the playback (invisible); the
  //             surface is the waveform PNG with a SoundCloud-style
  //             progress mask + optional album-cover backdrop. The
  //             shell's scrubber + JKL hotkeys + the bottom transport
  //             bar all work the same because they're wired off the
  //             controller, not the DOM element kind.
  //
  // We use one shared `mediaEl: HTMLMediaElement` ref so the transport
  // wiring is identical for both — HTMLAudioElement / HTMLVideoElement
  // both extend HTMLMediaElement and accept .play() / .pause() /
  // .currentTime / .playbackRate.
  //
  // Subtitle / VTT plumbing: one <track kind="subtitles"> per entry
  // in asset.metadata.{audio,video}.subtitle_tracks (the upcoming
  // Whisper STT phase will populate that array; until then it's empty
  // and zero tracks render). Tracks expect their VTT bytes at
  // /assets/{id}/variants/{variant_key} which the worker writes
  // alongside the cover/wave variants.

  import { onMount, onDestroy, tick as svelteTick, untrack } from 'svelte';
  import { api } from '$api/client';
  import { t } from '$stores/lang.svelte';
  import type { CaptionsCapability, FrameGoToResult, FrameReviewCapability, TimelineAddressing, ViewAsset, ViewController, ViewSubtitleTrack } from './controller';
  import type { SourceFrameDecoder } from './sourceFrameDecoder';
  import { formatElapsed, kindForExtension, TIME_UNITS_PER_SECOND } from './controller';

  interface SubtitleTrack {
    index: number;
    lang?: string;
    title?: string;
    format?: string;
    variant_key?: string;
    source?: string; // "embedded" | "whisper" | "manual"
  }

  interface AudioTags {
    title?: string;
    artist?: string;
    album?: string;
    album_artist?: string;
    date?: string;
    year?: string;
  }
  interface AudioMetadata {
    duration_s?: number;
    codec?: string;
    bitrate_kbps?: number;
    sample_rate_hz?: number;
    channels?: number;
    tags?: AudioTags;
    has_cover?: boolean;
    subtitle_tracks?: SubtitleTrack[];
  }
  interface VideoMetadata {
    subtitle_tracks?: SubtitleTrack[];
  }

  interface Props {
    asset: ViewAsset;
    controller: ViewController;
  }

  let { asset, controller = $bindable() }: Props = $props();

  // ── Derived: kind + per-kind URLs ─────────────────────────────────

  const kind = $derived(kindForExtension(asset.file_extension));
  const isAudio = $derived(kind === 'audio');

  const masterUrl   = $derived(`/api/v1/assets/${asset.id}/variants/hls/master.m3u8`);
  const fallbackUrl = $derived(`/api/v1/assets/${asset.id}/file`);
  const posterUrl   = $derived(`/api/v1/assets/${asset.id}/variants/poster`);
  const coverUrl    = $derived(`/api/v1/assets/${asset.id}/variants/cover`);
  const waveUrl     = $derived(`/api/v1/assets/${asset.id}/variants/screen`);
  const spriteVtt   = $derived(`/api/v1/assets/${asset.id}/variants/sprites.vtt`);
  const spritesJpg  = $derived(`/api/v1/assets/${asset.id}/variants/sprites.jpg`);

  // Per-kind metadata. Empty object fallback so optional-chain calls
  // don't crash before the asset has loaded.
  const audioMeta = $derived<AudioMetadata>(
    ((asset.metadata as Record<string, unknown> | null | undefined)?.audio as AudioMetadata | undefined) ?? {},
  );
  const videoMeta = $derived<VideoMetadata>(
    ((asset.metadata as Record<string, unknown> | null | undefined)?.video as VideoMetadata | undefined) ?? {},
  );

  // Subtitle tracks live next to the codec metadata. Both audio and
  // video can carry them — the player renders <track> for each.
  const legacyTracks = $derived<SubtitleTrack[]>(
    isAudio ? (audioMeta.subtitle_tracks ?? []) : (videoMeta.subtitle_tracks ?? []),
  );

  // Phase 1.18.B-3: top-level Asset.subtitle_tracks (uploaded via
  // POST /assets/{id}/subtitle-tracks). VTT lives in CAS — fetched
  // via /api/v1/storage/objects/{file_hash}. When the asset carries
  // both, the new uploads take priority (they're explicitly user-
  // managed); the legacy metadata array remains as fallback so
  // existing whisper-transcribed tracks keep playing.
  //
  // #1830: only GET /assets/{id} attaches uploads, so the asset route
  // hands them in (or a known []), while a post member arrives with them
  // NOT KNOWN (undefined). For that case this body, which is mounted only
  // for the one selected playable member, makes a single non-blocking
  // lookup of the same authorized endpoint (see the lookup effect below).
  //
  // Everything about that lookup belongs to ONE identity, the asset id
  // AND its file hash. The body is keyed by id only, so the same mounted
  // element can be handed the same id with a replacement file (a reload,
  // or another post carrying the member); a new identity cancels the old
  // lookup, starts its own, and the old result, bound to the old
  // identity, can no longer reach the track list even if it lands late.
  // The answer is accepted only if it is for the active asset and file
  // and readable; a failure leaves the legacy tracks in place. Playback
  // never waits for it.
  const fileIdentity = $derived(`${asset.id}|${asset.file_hash ?? ''}`);
  const lookupKey = $derived(asset.subtitle_tracks === undefined && !asset.restricted ? fileIdentity : null);
  let lookedUp = $state<{ key: string; tracks: ViewSubtitleTrack[] } | null>(null);
  const topLevelTracks = $derived<ViewSubtitleTrack[]>(
    asset.subtitle_tracks ?? (lookedUp && lookedUp.key === lookupKey ? lookedUp.tracks : []),
  );
  // Uploaded tracks first; legacy tracks only with a served variant.
  const subtitleTracks = $derived<SubtitleTrack[]>(
    topLevelTracks.length > 0
      ? topLevelTracks.map((t, i) => ({
          index: i,
          lang: t.lang,
          title: t.label || t.lang,
          format: t.source_format,
          variant_key: `__top:${t.file_hash}`,
          source: 'manual',
        }))
      : legacyTracks,
  );

  // Skip the cover layer entirely when the worker said there's no
  // embedded art. The fallback onerror handler still catches a
  // stale/missing variant; this just avoids the needless 404.
  const showCover = $derived(isAudio && audioMeta.has_cover === true);

  const tags          = $derived(audioMeta.tags ?? {});
  const displayTitle  = $derived(tags.title ?? asset.title ?? '');
  const displayArtist = $derived(tags.artist ?? tags.album_artist ?? '');
  const displayAlbum  = $derived(tags.album ?? '');

  // ── Local state ──────────────────────────────────────────────────

  let mediaEl: HTMLMediaElement | undefined = $state();
  let hls: any = null;

  // detectedFps is the timeline's unit rate, surfaced as controller.fps.
  // Audio uses 1000 (1 ms granularity per "frame") so the timecode reads
  // true milliseconds (DAW convention — M:SS.mmm) and scrubbing is
  // sample-precise. Shift+,/. still steps 10 frames, which at fps=1000
  // is the 10 ms increment most audio review actually wants; the bare
  // ,/. step is 1 ms for the rare "I need one sample over" case.
  //
  // Video (#729, ADR 0076) is time-addressed until a later slice proves
  // frame timing for the source being played: it runs on the same 1000
  // units/second base, but as a TIME base. Nothing measured a real rate
  // here (this used to default to 24 and present it as frames), so the
  // UI shows media time and steps by relative time seeks instead.
  let detectedFps = $state(TIME_UNITS_PER_SECOND);

  // How this body's timeline is addressed. Audio keeps its synthetic
  // 1 ms unit ('frames'); video is 'time' until frame addressing is
  // proven for its playback path, which is the switch a later slice
  // flips (tcVideo is the frame display it would use).
  const addressing: TimelineAddressing = $derived(isAudio ? 'frames' : 'time');

  // Waveform progress 0–100 — updated each rAF tick from the audio
  // element's currentTime. Local copy (not derived) so the CSS mask
  // re-style is cheap and doesn't recompute on every controller field.
  let progressPct = $state(0);

  // Horizontal zoom factor on the waveform (1 = fits viewport, 16 =
  // 16x detail with horizontal scroll). Drives `width: ${zoom * 100}%`
  // on the inner waveform layer; the outer container has
  // overflow-x-auto so the user can pan to any part of the track.
  // Wheel + Ctrl/Meta over the waveform changes this; auto-scroll
  // keeps the playhead in view as audio progresses.
  let waveformZoom = $state(1);
  const WAVEFORM_ZOOM_MIN = 1;
  const WAVEFORM_ZOOM_MAX = 16;
  let waveScrollEl: HTMLDivElement | undefined = $state();
  // The audio seek strip's height: its 1.75rem controls row plus the
  // slider. A short canvas (short landscape: the header, member strip and
  // transport leave it a few dozen pixels) gets the compact strip, the
  // slider alone, never taller than the canvas, so it can never spill over
  // the transport. AssetViewer measures the strip it gets (data-audio-strip)
  // to keep captions above it.
  const AUDIO_STRIP_HEIGHT = 'calc(1.75rem + clamp(2.75rem, 22%, 8rem))';
  const AUDIO_STRIP_COMPACT = 'min(100%, clamp(1.75rem, calc(100% - 3rem), 4rem))';
  const AUDIO_COMPACT_BELOW = 150;
  const AUDIO_INFO_MIN = 96;
  let audioBodyH = $state(0);
  const stripCompact = $derived(audioBodyH > 0 && audioBodyH < AUDIO_COMPACT_BELOW);

  // Loop derivations from controller — converting frames → percent of
  // total so the same mask + clip-path machinery used for the playhead
  // can render the loop band.
  const loopInPct = $derived(
    controller.totalFrames > 0 && controller.loopIn !== null
      ? Math.max(0, Math.min(100, (controller.loopIn / controller.totalFrames) * 100))
      : 0,
  );
  const loopOutPct = $derived(
    controller.totalFrames > 0 && controller.loopOut !== null
      ? Math.max(0, Math.min(100, (controller.loopOut / controller.totalFrames) * 100))
      : 0,
  );
  const hasLoop = $derived(
    controller.loopIn !== null
      && controller.loopOut !== null
      && controller.loopOut > controller.loopIn,
  );

  // ── Persistent volume / mute ─────────────────────────────────────

  const VOL_KEY = 'media.volume';
  const MUTE_KEY = 'media.muted';
  function readSavedVolume(): { vol: number; muted: boolean } {
    try {
      const v = localStorage.getItem(VOL_KEY);
      const m = localStorage.getItem(MUTE_KEY);
      // An unreadable or out-of-range stored level falls back to full.
      const n = v !== null ? Number(v) : NaN;
      return {
        vol: Number.isFinite(n) && n >= 0 && n <= 1 ? n : 1,
        // Audio defaults un-muted (the whole point is to listen);
        // video defaults muted to satisfy browser autoplay policy.
        muted: m === null ? !isAudio : m === '1',
      };
    } catch {
      return { vol: 1, muted: !isAudio };
    }
  }

  // ── Anchor formatting (controller surfaces this to the HUD) ──────

  // Video, frame-addressed: SMPTE-ish HH:MM:SS:FF. Only for a video whose
  // frame timing is proven; unused while every video is time-addressed.
  function tcVideo(frame: number): string {
    if (!Number.isFinite(frame) || frame < 0) frame = 0;
    const fr = Math.round(frame);
    const fpsR = Math.max(1, Math.round(detectedFps));
    const f = fr % fpsR;
    const totSec = Math.floor(fr / fpsR);
    const s = totSec % 60;
    const m = Math.floor(totSec / 60) % 60;
    const h = Math.floor(totSec / 3600);
    const pad = (n: number, w = 2) => n.toString().padStart(w, '0');
    return `${pad(h)}:${pad(m)}:${pad(s)}:${pad(f)}`;
  }
  // Video, time-addressed: elapsed media time, M:SS.mmm (H:MM:SS.mmm
  // from an hour). No frame field: there is no proven frame to name.
  function tcTime(units: number): string {
    return formatElapsed(units / Math.max(1, detectedFps));
  }
  // Audio: M:SS.mmm — millisecond precision (DAW idiom). Audio
  // listeners don't think in frames; mm:ss.mmm is the format every
  // serious audio tool (Audacity, Reaper, Pro Tools, Ableton) uses
  // for sub-second positions. We compute from the frame index using
  // detectedFps=1000, so the displayed ms is exact, not rounded.
  function tcAudio(frame: number): string {
    if (!Number.isFinite(frame) || frame < 0) frame = 0;
    const totalMs = Math.round(frame * (1000 / Math.max(1, detectedFps)));
    const m = Math.floor(totalMs / 60000);
    const s = Math.floor(totalMs / 1000) % 60;
    const ms = totalMs % 1000;
    return `${m}:${s.toString().padStart(2, '0')}.${ms.toString().padStart(3, '0')}`;
  }

  // ── Transport implementations (installed onto controller) ────────

  function play() {
    // Normal Play leaves Frame review and resumes from the same element,
    // at the last confirmed frame's elapsed time.
    if (reviewMine() && reviewMine()!.state !== 'off') exitReview();
    if (tailSeek) {
      // Starts at the requested time, not at the last picture (#1857).
      tailSeek.resume = true;
      controller.playing = true;
      return;
    }
    mediaEl?.play().catch(() => { /* autoplay policy gate; user can recover via play btn */ });
  }
  function pause() {
    // A pause while a typed frame opens is the user's: a refusal of that
    // frame must not resume playback over it.
    if (reviewMine()?.state === 'opening') openTouched = true;
    if (tailSeek) {
      tailSeek.resume = false;
      restoringPlay = false;
    }
    mediaEl?.pause();
    // Now, not when the event arrives: a scrub started in between would
    // take the video for playing and start it again on release.
    controller.playing = false;
  }
  /** Playing, or about to play once a seek past the last picture ends. */
  function playIntended(): boolean {
    return tailSeek ? tailSeek.resume : !!mediaEl && !mediaEl.paused;
  }
  /** The element's position, or the time a seek past the last picture is
   *  on its way to. */
  function clockSeconds(): number {
    return tailSeek ? tailSeek.target : (mediaEl?.currentTime ?? 0);
  }
  function togglePlay() {
    if (!mediaEl) return;
    if (playIntended()) pause(); else play();
  }
  function seekToFrame(frame: number) {
    if (!mediaEl) return;
    // A time seek (scrubber, jump, time step) leaves Frame review and goes
    // through the ordinary time path.
    if (reviewMine() && reviewMine()!.state !== 'off') exitReview(false);
    const f = Math.max(0, Math.min(controller.totalFrames, frame));
    seekSeconds(f / detectedFps);
    controller.currentFrame = f;
  }

  // ── Time seeks past the last picture (#1857) ─────────────────────
  // Sound can outlast the picture, and the 1 ms timeline can round up to
  // the exact end. Chromium draws nothing for a seek at or past the end of
  // the VIDEO track, so the previous picture stayed up. Such a seek goes to
  // the last picture first, waits until that is on screen, then goes on to
  // the requested time. The element stays paused in between, so no sound
  // plays from the wrong place.
  //
  // Only hls.js says where the video track ends. Native HLS, the original
  // file and an end that is not known yet seek directly, as before.
  let videoEnd: number | null = null;
  /** The seek on its way: the newest requested time, and whether playback
   *  continues there. `after` and `seen` are for onPicturePresented. */
  let tailSeek: { target: number; resume: boolean; startedAt: number; after: number; seen: boolean } | null = null;
  let tailTimer: ReturnType<typeof setTimeout> | null = null;
  /** The last picture was seen on screen and nothing has replaced it since.
   *  Never set by a wait that ran out. */
  let tailShown = false;
  /** Longest wait for that picture once the element has finished seeking. */
  const TAIL_PICTURE_WAIT_MS = 250;

  function seekSeconds(t: number) {
    if (!mediaEl) return;
    if (videoEnd !== null && t >= videoEnd) {
      if (tailSeek) {
        tailSeek.target = t; // already on its way: only the time is new
        return;
      }
      if (!tailShown || mediaEl.currentTime < lastPictureSeconds(videoEnd)) {
        tailSeek = { target: t, resume: !mediaEl.paused, startedAt: 0, after: 0, seen: false };
        mediaEl.pause();
        seekLastPicture(videoEnd);
        return;
      }
      mediaEl.currentTime = t;
      return;
    }
    tailShown = false;
    const resume = dropTailSeek()?.resume;
    mediaEl.currentTime = t;
    if (resume) play();
  }

  /** One timeline unit inside the video track. */
  function lastPictureSeconds(end: number): number {
    return end - 1 / detectedFps;
  }

  function seekLastPicture(end: number) {
    if (!mediaEl || !tailSeek) return;
    clearTailTimer();
    tailSeek.startedAt = performance.now();
    // Coming from inside the picture track, only a later picture counts.
    // From past its end nothing was drawn, once that seek is over.
    tailSeek.after = mediaEl.seeking || mediaEl.currentTime < end ? mediaEl.currentTime : -1;
    tailSeek.seen = false;
    mediaEl.currentTime = lastPictureSeconds(end);
  }

  function clearTailTimer() {
    if (tailTimer !== null) clearTimeout(tailTimer);
    tailTimer = null;
  }

  /** Forget the seek on its way; the caller decides what happens next. */
  function dropTailSeek() {
    clearTailTimer();
    const dropped = tailSeek;
    tailSeek = null;
    return dropped;
  }

  /** Second step: go to the requested time. `seen` says whether the last
   *  picture was presented; if not, the next such seek tries again. */
  function finishTailSeek(seen: boolean) {
    const done = dropTailSeek();
    if (!done || !mediaEl) return;
    tailShown = seen;
    mediaEl.currentTime = done.target;
    controller.currentFrame = toUnits(done.target);
    if (done.resume) play();
  }

  /** A picture reached the screen. It is the last one only if it was put
   *  there after our seek began and is not the picture of the position we
   *  came from, which can still arrive then. Chromium mostly reports the
   *  last one just BEFORE the element has finished seeking. */
  function onPicturePresented(presentedAt: number, mediaTime: number) {
    if (!mediaEl) return;
    if (tailSeek) {
      if (presentedAt < tailSeek.startedAt || mediaTime <= tailSeek.after) return;
      if (mediaEl.seeking) tailSeek.seen = true;
      else finishTailSeek(true);
    } else if (videoEnd !== null && mediaEl.currentTime < lastPictureSeconds(videoEnd)) {
      tailShown = false;
    }
  }

  /** The browser may show no new picture (it was already up): do not wait
   *  for one forever. */
  function onSeeked() {
    if (!tailSeek || !mediaEl || mediaEl.seeking) return;
    if (tailSeek.seen) return finishTailSeek(true);
    clearTailTimer();
    tailTimer = setTimeout(() => finishTailSeek(false), TAIL_PICTURE_WAIT_MS);
  }

  /** The video track's end, once hls.js has unpacked the last segment. It
   *  is kept when another rendition has not loaded its own yet. */
  function learnVideoEnd(end: unknown) {
    if (typeof end !== 'number' || !Number.isFinite(end) || end <= 0 || end === videoEnd) return;
    const first = videoEnd === null;
    videoEnd = end;
    tailShown = false;
    if (tailSeek) seekLastPicture(end);
    // Already past it: a seek got there before the end was known.
    else if (first && mediaEl && mediaEl.currentTime >= end) seekSeconds(mediaEl.currentTime);
  }
  function stepFrames(n: number) {
    pause();
    // Step from the element's own position, not controller.currentFrame:
    // that is written by the frame-presented callback, which can land
    // AFTER a seek with the previous frame's time and drag a quick second
    // step back to where the first one started. currentTime reflects a
    // seek as soon as it is set.
    const base = mediaEl ? Math.round(clockSeconds() * detectedFps) : controller.currentFrame;
    seekToFrame(base + n);
  }
  // Mute (#1830): flips the element's own `muted`. The volume is left as
  // it is, so unmuting returns to the remembered level; volumechange
  // persists both (VOL_KEY / MUTE_KEY) and mirrors them to the controller.
  function toggleMute() {
    if (!mediaEl) return;
    mediaEl.muted = !mediaEl.muted;
  }
  /** Volume (#1830): a bounded level on the element itself. A level above
   *  zero unmutes, so the change can be heard; zero is silent. The shown
   *  state is read back from the element, so it stays truthful where the
   *  browser ignores a programmatic volume. Never seeks or touches play. */
  function setVolume(v: number) {
    if (!mediaEl || !Number.isFinite(v)) return;
    const next = Math.max(0, Math.min(1, v));
    mediaEl.volume = next;
    // Unmute only for a positive level the element actually took (to the
    // slider's 1% precision): where the write is ignored, the old level
    // would otherwise come back unmuted, at whatever it was.
    if (next > 0 && mediaEl.muted && Math.abs(mediaEl.volume - next) < 0.005) mediaEl.muted = false;
    if (controller.mute) {
      controller.mute.volume = mediaEl.volume;
      controller.mute.muted = mediaEl.muted;
    }
  }
  function setRate(r: number) {
    if (!mediaEl) return;
    mediaEl.playbackRate = r;
    controller.rate = r;
  }

  // ── Frame review (#729, #1836) ───────────────────────────────────
  //
  // Exact ORIGINAL frames while paused, through the standalone decoder
  // (sourceFrameDecoder.ts). Offered only for a plausible original MP4/M4V
  // with a valid file hash, readable, with a known duration and WebCodecs.
  // Nothing is fetched until the user chooses Frame review: then the
  // review-timing sidecar is read and the decoder is imported and opened.
  // The <video> stays mounted with its source, tracks, rate and volume; a
  // passive canvas over it shows a frame only once it has been decoded and
  // proven, and the readout (controller.frameReview.ordinal) is set only
  // together with that paint. Absence of the sidecar, an unsupported or
  // unproven source, or any refusal leaves the ordinary time controls with
  // a short "unavailable" status, never a frame number.
  //
  // Every session is keyed by asset id AND file hash, and by a generation:
  // Play, a time seek, another file, losing access or leaving the view
  // ends it, disposes the decoder and drops any pending result.
  const REVIEW_EXTS = new Set(['mp4', 'm4v']);
  const REVIEW_HASH_RE = /^[0-9a-f]{64}$/;
  let reviewCanvas: HTMLCanvasElement | undefined = $state();
  let reviewShown = $state(false);
  let reviewGen = ++reviewSessionSeq;
  let reviewDecoder: SourceFrameDecoder | null = null;
  let reviewAbort: AbortController | null = null;
  /** The latest requested ordinal while a frame is being decoded. */
  let reviewPending: number | null = null;
  let reviewRate: { num: number; den: number } | null = null;
  // Exact requests (#1836): pointer scrub positions AND steps share one
  // producer. One decode is in flight at a time; the newest intent waits in
  // scrubNext, replacing any older one.
  let scrubInflight: number | null = null;
  /** The gesture the in-flight decode was requested for. */
  let scrubInflightGesture = 0;
  let scrubNext: number | null = null;
  /** The newest accepted exact target (pointer or step), null when the
   *  confirmed frame is the newest. A decoded frame may paint only while it
   *  is still this target, and steps count from it. */
  let scrubTarget: number | null = null;
  /** Gesture counter: a new gesture and a cancel both advance it, so no
   *  result of an earlier gesture can paint. */
  let scrubGesture = 0;
  /** A pointer scrub is open or still draining: a confirmed frame moves
   *  the readout and logical playhead only, never the media clock. */
  let scrubOpen = false;
  /** The gesture ended; sync the clock once the queue has drained. */
  let scrubEnded = false;
  /** The media clock lags the confirmed frame until release or Play. */
  let clockDeferred = false;

  /** This view's capability, when it is the one installed. */
  function reviewMine(): FrameReviewCapability | null {
    const rv = controller.frameReview;
    return rv && rv.enter === enterReview ? rv : null;
  }

  function reviewOffered(): boolean {
    const ext = (asset.file_extension ?? '').toLowerCase().replace(/^\./, '');
    return (
      !isAudio &&
      REVIEW_EXTS.has(ext) &&
      typeof asset.file_hash === 'string' &&
      REVIEW_HASH_RE.test(asset.file_hash) &&
      !asset.restricted &&
      controller.duration > 0 &&
      typeof window !== 'undefined' &&
      window.isSecureContext &&
      typeof VideoDecoder === 'function'
    );
  }

  /** Install or withdraw the capability to match the current asset. */
  function syncReviewOffer() {
    const mine = reviewMine();
    if (reviewOffered()) {
      if (!mine) {
        controller.frameReview = {
          state: 'off', ordinal: null, frameCount: null,
          enter: enterReview, exit: () => exitReview(), step: stepReview,
          session: null, scrubTo: scrubReview, endScrub: endScrubReview, goTo: goToReview,
        };
      }
    } else if (mine) {
      exitReview(false);
      controller.frameReview = null;
    }
  }

  function clearReviewCanvas() {
    reviewShown = false;
    const c = reviewCanvas;
    if (c) c.getContext('2d')?.clearRect(0, 0, c.width, c.height);
  }

  /** End the session: nothing pending can publish after this. */
  function endReviewSession() {
    reviewGen = ++reviewSessionSeq;
    reviewAbort?.abort();
    reviewAbort = null;
    try { reviewDecoder?.dispose(); } catch { /* already gone */ }
    reviewDecoder = null;
    reviewPending = null;
    reviewRate = null;
    scrubInflight = null;
    scrubNext = null;
    scrubTarget = null;
    scrubGesture++;
    scrubOpen = false;
    scrubEnded = false;
    clockDeferred = false;
    clearReviewCanvas();
  }

  /** Leave review. `sync` first moves the media clock to the last
   *  confirmed frame when a pointer scrub left it behind (Play, the menu);
   *  a caller about to seek or replace the media passes false. */
  function exitReview(sync = true) {
    if (sync) syncClockToConfirmed();
    endReviewSession();
    const rv = reviewMine();
    if (rv) {
      // The verified count stays: it is a fact about this file, and bounds
      // a typed frame. Another file clears it.
      rv.state = 'off';
      rv.ordinal = null;
      rv.session = null;
    }
  }

  function failReview() {
    // Ordinary time controls continue from the last confirmed frame.
    syncClockToConfirmed();
    failedSession = reviewGen;
    endReviewSession();
    failedInto = reviewGen;
    const rv = reviewMine();
    if (rv) {
      rv.state = 'unavailable';
      rv.ordinal = null;
      rv.frameCount = null;
      rv.session = null;
    }
  }

  /** Elapsed time of source frame k, inside the ordinary media bounds. */
  function confirmedElapsed(k: number, rate: { num: number; den: number }): number {
    const d = mediaEl && Number.isFinite(mediaEl.duration) ? mediaEl.duration : Infinity;
    return Math.min((k * rate.den) / rate.num, d);
  }

  /** True while exact review owns the shown position: frame-presented
   *  and time callbacks must not overwrite it. */
  function reviewHoldsClock(): boolean {
    const rv = reviewMine();
    return !!rv && rv.state === 'active' && rv.ordinal !== null && reviewRate !== null;
  }

  /** Move the media clock to the last confirmed exact frame, once, when a
   *  pointer scrub left it behind. */
  function syncClockToConfirmed() {
    const rv = reviewMine();
    const deferred = clockDeferred;
    clockDeferred = false;
    if (!deferred || !mediaEl || !reviewRate || !rv || rv.ordinal === null) return;
    const t = confirmedElapsed(rv.ordinal, reviewRate);
    mediaEl.currentTime = t;
    controller.currentFrame = toUnits(t);
  }

  /** The source frame whose interval holds an elapsed time (a hint only:
   *  the decoder proves the frame itself). Frame 0 starts at elapsed 0. */
  function ordinalForSeconds(t: number, count: number, rate: { num: number; den: number }): number {
    const k = Math.floor((Number.isFinite(t) ? Math.max(0, t) : 0) * (rate.num / rate.den) + 1e-6);
    return Math.max(0, Math.min(count - 1, k));
  }

  /** Typed open in progress: resume playback if its frame is refused. */
  let openResume = false;
  /** The user acted on playback during the typed open (a pause). */
  let openTouched = false;
  /** The session failReview ended, and the generation it left behind: a
   *  refusal is this open's own only while nothing newer has started. */
  let failedSession = 0;
  let failedInto = 0;
  /** One native play event is ours (restoring playback after a refused
   *  typed frame): it must not dismiss the unavailable status. */
  let restoringPlay = false;

  /** Open exact review: at the current time (the Playback settings entry),
   *  or with a typed `target` as its FIRST frame (#729), so no current-time
   *  frame is painted on the way. A typed request while opening restarts
   *  the open with the newest target. */
  async function enterReview(target?: number): Promise<FrameGoToResult> {
    const rv = reviewMine();
    if (!rv || !mediaEl) return { kind: 'unavailable' };
    const typed = typeof target === 'number';
    if (rv.state === 'active' || (rv.state === 'opening' && !typed)) return { kind: 'superseded' };
    // A restarted open carries the effective play state: the one the first
    // open found, unless the user paused since (that pause wins).
    const resume = typed && (rv.state === 'opening' ? openResume && !openTouched : playIntended());
    endReviewSession();
    const gen = reviewGen;
    const identity = fileIdentity;
    const assetId = asset.id;
    const hash = asset.file_hash as string;
    const abort = new AbortController();
    reviewAbort = abort;
    openResume = resume;
    openTouched = false;
    rv.state = 'opening';
    rv.ordinal = null;
    rv.session = gen;
    // A seek past the last picture may finish while this opens, paused.
    if (tailSeek) tailSeek.resume = false;
    mediaEl.pause();
    const startSeconds = clockSeconds();
    const live = () => gen === reviewGen && !destroyed && fileIdentity === identity && reviewMine() !== null;
    /** A refused typed frame: ordinary playback continues as it was before
     *  the attempt (playing again only if it was playing, nobody paused
     *  meanwhile, and the same file is still mounted). */
    const restore = () => {
      if (!resume || openTouched || destroyed || fileIdentity !== identity || !mediaEl || !mediaEl.paused) return;
      restoringPlay = true;
      if (tailSeek) {
        tailSeek.resume = true;
        return;
      }
      mediaEl.play().catch(() => { restoringPlay = false; });
    };
    try {
      const res = await fetch(`/api/v1/assets/${assetId}/variants/review-timing-v1.json`, {
        credentials: 'include', cache: 'no-store', signal: abort.signal,
      });
      if (!live()) return { kind: 'superseded' };
      if (!res.ok) throw new Error(`review timing ${res.status}`);
      const timing: unknown = await res.json();
      if (!live()) return { kind: 'superseded' };
      const mod = await import('./sourceFrameDecoder');
      if (!live()) return { kind: 'superseded' };
      const dec = await mod.openSourceFrameDecoder({ assetId, expectedFileHash: hash, timing, signal: abort.signal });
      if (!live()) {
        dec.dispose();
        return { kind: 'superseded' };
      }
      reviewDecoder = dec;
      reviewRate = dec.frameRate;
      reviewMine()!.frameCount = dec.frameCount;
      if (typed && target >= dec.frameCount) {
        // Not honoured: back to ordinary playback, where and as it was.
        exitReview(false);
        restore();
        return { kind: 'out_of_range', max: dec.frameCount - 1 };
      }
      await showReviewFrame(typed ? target : ordinalForSeconds(startSeconds, dec.frameCount, dec.frameRate), gen);
      if (live() && reviewMine()?.state === 'active') return { kind: 'ok' };
      // The first frame was refused (failReview ended THIS session, and
      // nothing newer started since) or a newer intent took over.
      const now = reviewMine();
      if (
        now?.state === 'unavailable' && failedSession === gen && reviewGen === failedInto &&
        !destroyed && fileIdentity === identity
      ) {
        restore();
        return { kind: 'unavailable' };
      }
      return { kind: 'superseded' };
    } catch {
      if (live()) {
        failReview();
        restore();
        return { kind: 'unavailable' };
      }
      return { kind: 'superseded' };
    }
  }

  /** A typed frame (#729): the newest target while active, else a lazy
   *  open with it as the first frame. */
  function goToReview(k: number): Promise<FrameGoToResult> {
    const rv = reviewMine();
    if (!rv || !mediaEl || !Number.isSafeInteger(k) || k < 0) return Promise.resolve({ kind: 'unavailable' });
    if (rv.frameCount !== null && k >= rv.frameCount) {
      return Promise.resolve({ kind: 'out_of_range', max: rv.frameCount - 1 });
    }
    if (rv.state === 'active') {
      requestExact(k, reviewGen);
      return Promise.resolve({ kind: 'ok' });
    }
    return enterReview(k);
  }

  /** Decode and paint ordinal k; only the newest request may publish.
   *  `current` (pointer scrub) must still hold when the frame is decoded,
   *  or the frame is closed unpainted. */
  async function showReviewFrame(k: number, gen: number, current?: () => boolean) {
    const dec = reviewDecoder;
    if (!dec || gen !== reviewGen) return;
    reviewPending = k;
    let frame;
    try {
      frame = await dec.frameAt(k);
    } catch (e) {
      if (gen !== reviewGen) return;
      const reason = (e as { reason?: string } | null)?.reason;
      if (reason === 'superseded') return; // a newer step owns the canvas
      failReview();
      return;
    }
    const c = reviewCanvas;
    if (gen !== reviewGen || reviewPending !== k || !c || (current && !current())) {
      frame.close();
      return;
    }
    try {
      c.width = frame.width;
      c.height = frame.height;
      const ctx = c.getContext('2d');
      if (!ctx) throw new Error('no 2d context');
      frame.sample.draw(ctx, 0, 0, frame.width, frame.height);
    } catch {
      frame.close();
      failReview();
      return;
    } finally {
      frame.close();
    }
    reviewPending = null;
    const rv = reviewMine();
    if (!rv) return;
    // Readout and pixels change together.
    rv.ordinal = k;
    rv.state = 'active';
    reviewShown = true;
    // Keep elapsed time on the confirmed frame (ordinary media bounds).
    // During a pointer scrub only the logical playhead moves; the media
    // clock is synced once on release or Play, not per pointer frame.
    dropTailSeek(); // the exact frame owns the clock now
    if (mediaEl && reviewRate) {
      const t = confirmedElapsed(k, reviewRate);
      controller.currentFrame = toUnits(t);
      if (scrubOpen) {
        clockDeferred = true;
      } else {
        mediaEl.currentTime = t;
        clockDeferred = false;
      }
    }
  }

  /** Exact pointer scrub (#1836): the rail position names the source frame
   *  whose interval holds it, through the same planner and decoder as the
   *  step controls. */
  function scrubReview(seconds: number, session: number): boolean {
    const rv = reviewMine();
    if (
      !rv || rv.state !== 'active' || rv.session !== session || session !== reviewGen ||
      !reviewDecoder || !reviewRate || rv.frameCount === null || !Number.isFinite(seconds)
    ) return false;
    const end = controller.duration;
    const k = seconds <= 0
      ? 0
      : end > 0 && seconds >= end
        ? rv.frameCount - 1
        : ordinalForSeconds(seconds, rv.frameCount, reviewRate);
    if (!scrubOpen) scrubGesture++; // a new gesture
    scrubOpen = true;
    scrubEnded = false;
    requestExact(k, session);
    return true;
  }

  /** Step by n source frames from the newest accepted target (the last
   *  confirmed frame only when nothing valid is pending), through the same
   *  producer as the pointer. */
  function stepReview(n: number) {
    const rv = reviewMine();
    if (!rv || rv.state !== 'active' || !reviewDecoder || rv.frameCount === null || !Number.isSafeInteger(n)) return;
    const base = scrubTarget ?? rv.ordinal ?? 0;
    const k = Math.max(0, Math.min(rv.frameCount - 1, base + n));
    if (k === base) return; // clamped at an end: nothing changes
    requestExact(k, reviewGen);
  }

  /** Accept k as the newest exact intent of this session. */
  function requestExact(k: number, session: number) {
    const rv = reviewMine();
    if (!rv || session !== reviewGen) return;
    scrubTarget = k;
    if (scrubInflight !== null) {
      // One decode at a time. The in-flight one covers k only when it was
      // requested for this gesture; anything else waits as the newest
      // intent, and the in-flight result is closed unpainted.
      scrubNext = k === scrubInflight && scrubInflightGesture === scrubGesture ? null : k;
      return;
    }
    scrubNext = null;
    if (k === rv.ordinal) {
      scrubTarget = null; // already the confirmed frame
      return;
    }
    void runExact(k, session);
  }

  async function runExact(k: number, session: number) {
    const gesture = scrubGesture;
    scrubInflight = k;
    scrubInflightGesture = gesture;
    // Paint only while k is still the newest target of the same gesture,
    // in the same session (no cancel, no newer position or step).
    await showReviewFrame(k, session, () => session === reviewGen && scrubGesture === gesture && scrubTarget === k);
    // A finished session (Play, a refusal, another file) already reset
    // every field; nothing of it may run on.
    if (session !== reviewGen) return;
    scrubInflight = null;
    // An unpainted result leaves no pending request behind.
    if (reviewPending === k) reviewPending = null;
    const rv = reviewMine();
    const confirmed = rv?.ordinal ?? null;
    if (scrubTarget === confirmed) scrubTarget = null;
    const next = scrubNext;
    scrubNext = null;
    if (rv && rv.state === 'active' && next !== null && next !== confirmed) {
      void runExact(next, session);
      return;
    }
    drainScrub();
  }

  function drainScrub() {
    if (!scrubEnded || scrubInflight !== null || scrubNext !== null) return;
    scrubOpen = false;
    scrubEnded = false;
    syncClockToConfirmed();
  }

  function endScrubReview(commit: boolean, session: number) {
    const rv = reviewMine();
    if (!rv || rv.session !== session || session !== reviewGen || !scrubOpen) return;
    scrubEnded = true;
    if (!commit) {
      // Cancel: nothing unconfirmed may publish; the last confirmed frame
      // stays on screen.
      scrubNext = null;
      scrubTarget = null;
      scrubGesture++;
    }
    drainScrub();
  }

  // Another file (same id, replaced bytes), or losing access, ends the
  // session and re-evaluates the offer.
  $effect(() => {
    void fileIdentity;
    void asset.restricted;
    untrack(() => {
      if (reviewMine() && reviewMine()!.state !== 'off') exitReview(false);
      const rv = reviewMine();
      if (rv) rv.frameCount = null; // another file: its count is unknown
      syncReviewOffer();
    });
  });

  // ── Lifecycle ────────────────────────────────────────────────────

  onMount(async () => {
    if (!mediaEl) return;

    // Install controller BEFORE async work so the shell's buttons
    // function even while HLS is resolving.
    controller.kind = isAudio ? 'audio' : 'video';
    controller.hasTimeline = true;
    controller.addressing = addressing;
    if (isAudio) {
      detectedFps = 1000;
      controller.formatAnchor = tcAudio;
      controller.spritesUrl = '';
      controller.spritesVttUrl = '';
    } else {
      detectedFps = TIME_UNITS_PER_SECOND;
      controller.spritesUrl = spritesJpg;
      controller.spritesVttUrl = spriteVtt;
      controller.formatAnchor = addressing === 'time' ? tcTime : tcVideo;
    }
    controller.play = play;
    controller.pause = pause;
    controller.togglePlay = togglePlay;
    controller.seekToFrame = seekToFrame;
    controller.stepFrames = stepFrames;
    controller.setRate = setRate;

    const { vol, muted } = readSavedVolume();
    mediaEl.volume = vol;
    mediaEl.muted = muted;
    controller.mute = { muted: mediaEl.muted, volume: mediaEl.volume, toggle: toggleMute, setVolume };
    mediaEl.autoplay = true;
    (mediaEl as HTMLVideoElement).playsInline = true;
    if (!isAudio) {
      (mediaEl as HTMLVideoElement).poster = posterUrl;
    }

    mediaEl.addEventListener('play', () => {
      controller.playing = true;
      if (tailSeek && mediaEl && !mediaEl.paused) {
        // Played from outside the transport (a media key): same rule.
        tailSeek.resume = true;
        mediaEl.pause();
        return;
      }
      // Playback from anywhere leaves Frame review, except our own restore
      // after a refused typed frame: its unavailable status stays.
      if (restoringPlay) {
        restoringPlay = false;
        return;
      }
      if (reviewMine() && reviewMine()!.state !== 'off') exitReview();
    });
    mediaEl.addEventListener('pause', () => (controller.playing = tailSeek?.resume ?? false));
    mediaEl.addEventListener('seeked', onSeeked);
    mediaEl.addEventListener('volumechange', () => {
      if (!mediaEl) return;
      if (controller.mute) {
        controller.mute.muted = mediaEl.muted;
        controller.mute.volume = mediaEl.volume;
      }
      try {
        localStorage.setItem(VOL_KEY, String(mediaEl.volume));
        localStorage.setItem(MUTE_KEY, mediaEl.muted ? '1' : '0');
      } catch { /* ignore */ }
    });

    // Source attachment. Audio skips HLS (no audio-only ladders); video
    // tries HLS first, falls back to /file on any error.
    if (isAudio) {
      mediaEl.src = fallbackUrl;
      mediaEl.addEventListener('loadedmetadata', () => play(), { once: true });
    } else {
      let useHLS = false;
      try {
        const head = await fetch(masterUrl, { method: 'GET', credentials: 'include' });
        useHLS = head.ok;
      } catch {
        useHLS = false;
      }
      let nativeHLS = useHLS && !!mediaEl?.canPlayType('application/vnd.apple.mpegurl');
      // Chromium's own HLS player never loads the last frames of our MPEG-TS
      // previews, and a seek into them never finishes (#1857), so there
      // hls.js goes first. `navigator.vendor` is a fixed string in Chromium's
      // engine and, unlike client hints, is present on plain HTTP; WebKit
      // (Safari, every iOS browser) and Gecko report other values. Without
      // MSE, or if the chunk does not load, native HLS is still used.
      if (nativeHLS && navigator.vendor === 'Google Inc.') {
        nativeHLS = !(await import('hls.js').then((m) => m.default.isSupported(), () => false));
      }
      // The view may have gone while the preview or the player was loading.
      if (destroyed || !mediaEl) return;
      if (nativeHLS) {
        mediaEl.src = masterUrl;
        mediaEl.addEventListener('loadedmetadata', () => play(), { once: true });
      } else if (useHLS) {
        try {
          const mod = await import('hls.js');
          if (destroyed) return;
          const Hls = mod.default;
          if (Hls.isSupported()) {
            hls = new Hls({ enableWorker: true, lowLatencyMode: false });
            hls.loadSource(masterUrl);
            hls.attachMedia(mediaEl);
            hls.on(Hls.Events.MANIFEST_PARSED, () => play());
            hls.on(Hls.Events.FRAG_BUFFERED, (_e: unknown, { frag }: any) => {
              const details = hls?.levels[frag.level]?.details;
              if (frag.type !== 'main' || !details || details.live || frag.sn !== details.endSN) return;
              learnVideoEnd(frag.elementaryStreams?.video?.endPTS);
            });
            hls.on(Hls.Events.ERROR, (_e: unknown, data: any) => {
              if (data?.fatal) {
                try { hls?.destroy(); } catch { /* ignore */ }
                hls = null;
                // The original file has its own timeline.
                dropTailSeek();
                videoEnd = null;
                tailShown = false;
                if (mediaEl) {
                  mediaEl.src = fallbackUrl;
                  mediaEl.addEventListener('loadedmetadata', () => play(), { once: true });
                }
              }
            });
          } else if (mediaEl) {
            mediaEl.src = fallbackUrl;
            mediaEl.addEventListener('loadedmetadata', () => play(), { once: true });
          }
        } catch {
          if (mediaEl) {
            mediaEl.src = fallbackUrl;
            mediaEl.addEventListener('loadedmetadata', () => play(), { once: true });
          }
        }
      } else {
        mediaEl.src = fallbackUrl;
        mediaEl.addEventListener('loadedmetadata', () => play(), { once: true });
      }
    }

    // Progress sync. Video uses requestVideoFrameCallback for frame-
    // accurate timing; audio uses a plain rAF tick (no rVFC for
    // HTMLAudioElement). Both write controller.currentFrame so the
    // shell's scrubber tracks the playhead; audio additionally updates
    // progressPct for the waveform mask.
    if (!isAudio && 'requestVideoFrameCallback' in mediaEl) {
      // The element this chain belongs to. A callback that arrives after
      // the view is gone, or after the element was replaced, writes
      // nothing: the controller is shared with whatever is mounted next.
      const el = mediaEl;
      const cb = (_now: number, meta: any) => {
        if (destroyed || mediaEl !== el) return;
        onPicturePresented(typeof meta?.presentationTime === 'number' ? meta.presentationTime : _now, meta?.mediaTime ?? -1);
        if (reviewHoldsClock()) {
          // Exact review owns the shown position (#1836).
          (el as any).requestVideoFrameCallback(cb);
          return;
        }
        if (addressing === 'time' || tailSeek) {
          // Time-addressed video (#1836): progress is the element's live
          // position. A presented-frame callback can arrive late, carrying
          // the time of a frame from BEFORE the latest seek (a held drag,
          // a release); writing that would jump the playhead, HUD and
          // slider backwards while the media is already at the target.
          controller.currentFrame = toUnits(clockSeconds());
        } else if (typeof meta?.mediaTime === 'number') {
          // Frame-addressed: the presented frame's own time is the truth.
          controller.currentFrame = toUnits(meta.mediaTime);
        }
        (el as any).requestVideoFrameCallback(cb);
      };
      (el as any).requestVideoFrameCallback(cb);
    } else {
      const tick = () => {
        if (!mediaEl) return;
        const t = mediaEl.currentTime;
        if (!reviewHoldsClock()) controller.currentFrame = toUnits(t);
        if (isAudio && controller.totalFrames > 0) {
          progressPct = (controller.currentFrame / controller.totalFrames) * 100;
        }
        requestAnimationFrame(tick);
      };
      requestAnimationFrame(tick);
    }
  });

  // Set on unmount so late frame callbacks stop writing (see the
  // requestVideoFrameCallback chain in onMount).
  let destroyed = false;

  // ── Uploaded subtitle lookup (#1830) ─────────────────────────────
  // One exact request per unknown identity (lookupKey only changes when
  // the id, the file or knowledge of the tracks does), cancelled when
  // that identity ends. The result is checked against the request AND
  // the identity active when it lands, then stored with its key.
  $effect(() => {
    const key = lookupKey;
    if (!key) return;
    const sep = key.indexOf('|');
    const id = key.slice(0, sep);
    const fileHash = key.slice(sep + 1) || null;
    const ctrl = new AbortController();
    void (async () => {
      try {
        const { data } = await api.GET('/assets/{id}', { params: { path: { id } }, signal: ctrl.signal });
        if (destroyed || ctrl.signal.aborted || !data || lookupKey !== key) return;
        // Same asset, same file, readable: anything else is not this
        // identity's answer (a replaced file, or a withheld placeholder).
        if (data.id !== id || data.restricted || (data.file_hash ?? null) !== fileHash) return;
        lookedUp = { key, tracks: data.subtitle_tracks ?? [] };
      } catch {
        // Aborted (identity changed or unmount) or failed: keep legacy.
      }
    })();
    return () => ctrl.abort();
  });

  // ── Captions (#1830) ─────────────────────────────────────────────
  // The native <track> elements rendered below are the one source of
  // truth: their URLs, labels and languages. Only subtitles / captions
  // tracks are selectable; the video's sprite `metadata` track is never
  // touched. The chosen track runs in `hidden` mode (the browser loads
  // and times its cues but draws nothing, which is also all an <audio>
  // element can do) and every other selectable track is `disabled`. Its
  // active cues are mirrored as plain text into controller.captions.cue
  // for the shell's single overlay: the browser's own cue-to-DOM
  // conversion supplies the text, so cue markup is dropped, never
  // rendered, and no WebVTT is parsed here. A generation counter retires
  // late load / cuechange deliveries from a track that is no longer the
  // chosen one, and unmount disables every track and clears the cue.
  let captionEls: HTMLTrackElement[] = [];
  let captionGen = 0;
  let activeCaption: { el: HTMLTrackElement; track: TextTrack; gen: number } | null = null;
  const failedCaptions = new WeakSet<HTMLTrackElement>();

  function ownCaptions(): CaptionsCapability | null {
    const c = controller.captions;
    return c && c.setEnabled === setCaptionsEnabled ? c : null;
  }
  function activeCueText(track: TextTrack): string {
    const cues = track.activeCues;
    if (!cues) return '';
    const lines: string[] = [];
    for (let i = 0; i < cues.length; i++) {
      const cue = cues[i] as VTTCue;
      let text = '';
      try {
        text = typeof cue.getCueAsHTML === 'function' ? (cue.getCueAsHTML().textContent ?? '') : (cue.text ?? '');
      } catch {
        text = cue.text ?? '';
      }
      if (text.trim()) lines.push(text);
    }
    return lines.join('\n');
  }
  function onCaptionCueChange() {
    const a = activeCaption;
    const c = ownCaptions();
    if (destroyed || !a || !c || a.gen !== captionGen) return;
    c.cue = activeCueText(a.track);
  }
  function onCaptionLoad(e: Event) {
    const a = activeCaption;
    if (destroyed || !a || a.el !== e.currentTarget || a.gen !== captionGen) return;
    onCaptionCueChange();
  }
  function onCaptionError(e: Event) {
    // A track whose file cannot be loaded is not usable: drop it.
    const el = e.currentTarget as HTMLTrackElement;
    if (destroyed || failedCaptions.has(el)) return;
    failedCaptions.add(el);
    syncCaptionTracks();
  }
  function releaseActiveCaption() {
    const a = activeCaption;
    activeCaption = null;
    captionGen++;
    if (!a) return;
    a.track.removeEventListener('cuechange', onCaptionCueChange);
    a.el.removeEventListener('load', onCaptionLoad);
  }
  /** Put every selectable track in the mode the capability asks for. */
  function applyCaptionMode() {
    const c = ownCaptions();
    releaseActiveCaption();
    for (let i = 0; i < captionEls.length; i++) {
      const on = !!c && c.enabled && i === c.selected;
      captionEls[i].track.mode = on ? 'hidden' : 'disabled';
    }
    if (!c) return;
    c.cue = '';
    if (!c.enabled) return;
    const el = captionEls[c.selected];
    if (!el) return;
    activeCaption = { el, track: el.track, gen: captionGen };
    el.track.addEventListener('cuechange', onCaptionCueChange);
    el.addEventListener('load', onCaptionLoad);
    // An already-loaded track has its active cues now; a loading one
    // reports through load / cuechange.
    if (el.readyState === 2) onCaptionCueChange();
  }
  function setCaptionsEnabled(on: boolean) {
    const c = ownCaptions();
    if (!c || c.tracks.length === 0) return;
    c.enabled = on;
    applyCaptionMode();
  }
  function selectCaptions(id: number) {
    const c = ownCaptions();
    if (!c || id < 0 || id >= c.tracks.length) return;
    c.selected = id;
    c.enabled = true;
    applyCaptionMode();
  }
  /** (Re)read the selectable tracks from the DOM and (re)install the
   *  capability, keeping the chosen track by language and label when it
   *  is still there. */
  let captionsFor = '';
  function syncCaptionTracks() {
    if (destroyed || !mediaEl) return;
    // A previous choice and on/off state carry over only for the same
    // asset file; a replacement file starts with captions off.
    const prev = captionsFor === fileIdentity ? ownCaptions() : null;
    const prevChoice = prev && prev.tracks[prev.selected];
    for (const el of captionEls) el.removeEventListener('error', onCaptionError);
    const els = Array.from(mediaEl.querySelectorAll('track')).filter(
      (el) => (el.kind === 'subtitles' || el.kind === 'captions') && !failedCaptions.has(el),
    );
    captionEls = els;
    for (const el of els) el.addEventListener('error', onCaptionError);
    if (els.length === 0) {
      releaseActiveCaption();
      if (ownCaptions()) controller.captions = null;
      return;
    }
    const tracks = els.map((el, i) => ({
      id: i,
      label: el.label || el.srclang || `Track ${i + 1}`,
      lang: el.srclang || '',
    }));
    let selected = 0;
    if (prevChoice) {
      const keep = tracks.findIndex((t) => t.lang === prevChoice.lang && t.label === prevChoice.label);
      if (keep >= 0) selected = keep;
    }
    controller.captions = {
      tracks,
      selected,
      enabled: prev ? prev.enabled : false,
      cue: '',
      setEnabled: setCaptionsEnabled,
      select: selectCaptions,
    };
    captionsFor = fileIdentity;
    applyCaptionMode();
  }
  function teardownCaptions() {
    releaseActiveCaption();
    for (const el of captionEls) {
      el.removeEventListener('error', onCaptionError);
      try { el.track.mode = 'disabled'; } catch { /* ignore */ }
    }
    captionEls = [];
    if (ownCaptions()) controller.captions = null;
  }
  // Rebuild after the track list renders (mount, and whenever the
  // declared tracks change for this asset).
  $effect(() => {
    void subtitleTracks;
    void fileIdentity;
    if (!mediaEl) return;
    void svelteTick().then(syncCaptionTracks);
  });

  onDestroy(() => {
    destroyed = true;
    // The mute capability belongs to this body's element.
    if (controller.mute?.toggle === toggleMute) controller.mute = null;
    // Frame review: dispose the decoder and withdraw the capability.
    endReviewSession();
    if (reviewMine()) controller.frameReview = null;
    teardownCaptions();
    dropTailSeek();
    if (hls) {
      try { hls.destroy(); } catch { /* ignore */ }
      hls = null;
    }
  });

  /** A position in timeline units, never past the known total (#1830).
   *  Display state only: the element's own position is untouched. HLS can
   *  report a duration a little shorter than the last presented time,
   *  which showed as "1:02.750 / 1:02.733". */
  function toUnits(seconds: number): number {
    const u = Math.round(seconds * detectedFps);
    return controller.totalFrames > 0 ? Math.min(u, controller.totalFrames) : u;
  }

  /** Adopt the element's CURRENT duration when it is a real one (finite and
   *  positive); an unknown, live or zero duration publishes nothing. Runs on
   *  loadedmetadata and on every durationchange, so a corrected duration
   *  replaces the first one, and the shown position follows it. */
  function applyDuration() {
    if (!mediaEl) return;
    const d = mediaEl.duration;
    if (!Number.isFinite(d) || d <= 0) return;
    controller.duration = d;
    controller.totalFrames = Math.round(d * detectedFps);
    const rv = reviewMine();
    controller.currentFrame = reviewHoldsClock() && rv && rv.ordinal !== null && reviewRate
      ? toUnits(confirmedElapsed(rv.ordinal, reviewRate))
      : toUnits(clockSeconds());
    syncReviewOffer();
  }

  function onLoadedMetadata() {
    if (!mediaEl) return;
    applyDuration();
    controller.fps = detectedFps;
    if (isAudio) {
      const parts = [
        audioMeta.codec?.toUpperCase(),
        audioMeta.bitrate_kbps ? `${audioMeta.bitrate_kbps} kbps` : null,
        audioMeta.sample_rate_hz ? `${(audioMeta.sample_rate_hz / 1000).toFixed(1)} kHz` : null,
        audioMeta.channels
          ? (audioMeta.channels === 1 ? 'mono' : audioMeta.channels === 2 ? 'stereo' : `${audioMeta.channels}ch`)
          : null,
      ].filter(Boolean);
      controller.hudExtra = parts.join(' · ');
    } else if (addressing === 'time') {
      // The element's real picture size; never a rate nobody measured.
      const v = mediaEl as HTMLVideoElement;
      controller.hudExtra = v.videoWidth > 0 && v.videoHeight > 0 ? `${v.videoWidth}×${v.videoHeight}` : '';
    } else {
      controller.hudExtra = `${detectedFps.toFixed(2)} fps`;
    }
  }

  // ── Audio seek surface (#1834) ───────────────────────────────────
  //
  // For audio this body owns the ONE seek control (the shell draws no
  // second rail for it). It is a single slider element whose picture is
  // the server's waveform derivative when that loaded and decoded, and a
  // plain rail otherwise (pending, missing, unreadable, or still loading),
  // so focus and playback survive the swap. It seeks through the same
  // seekToFrame every other control uses, so it agrees with the transport
  // clock and bounds, and it offers no range while the duration is unknown.
  //
  //   press / tap          → seek there; a paused clip stays paused
  //   drag                 → follows the pointer, at most one seek per
  //                          animation frame, exact on release
  //   shift + drag         → set the loop region (in ≤ out)
  //   Home / End           → start / end (arrows keep the shell's steps)
  //   Ctrl/Meta + wheel    → zoom around the pointer; − / + / reset in the
  //                          strip's own controls do the same around the
  //                          playhead
  //   wheel (no modifier)  → falls through to the shell's step scrub

  const audioSeekable = $derived(controller.totalFrames > 0);

  // The waveform derivative, read once per asset file and decoded before
  // use. One object URL feeds both mask layers (no second request); it is
  // revoked, and a read still in flight cancelled, when the file changes
  // or the body unmounts.
  let waveStatus = $state<'loading' | 'ready' | 'fallback'>('loading');
  let waveObjectUrl = $state<string | null>(null);
  $effect(() => {
    if (!isAudio) return;
    void fileIdentity;
    const url = waveUrl;
    const ctrl = new AbortController();
    let made: string | null = null;
    waveStatus = 'loading';
    waveObjectUrl = null;
    void (async () => {
      try {
        const res = await fetch(url, { credentials: 'include', signal: ctrl.signal });
        if (!res.ok) throw new Error(`waveform ${res.status}`);
        const blob = await res.blob();
        if (ctrl.signal.aborted) return;
        made = URL.createObjectURL(blob);
        const img = new Image();
        img.src = made;
        await img.decode();
        if (ctrl.signal.aborted) return;
        if (!img.naturalWidth || !img.naturalHeight) throw new Error('waveform empty');
        waveObjectUrl = made;
        waveStatus = 'ready';
      } catch {
        if (ctrl.signal.aborted) return;
        if (made) {
          URL.revokeObjectURL(made);
          made = null;
        }
        waveStatus = 'fallback';
      }
    })();
    return () => {
      ctrl.abort();
      if (made) URL.revokeObjectURL(made);
    };
  });

  interface WaveDrag {
    pointerId: number;
    loop: boolean;
    startFrame: number;
    pendingFrame: number | null;
    raf: number | null;
  }
  let waveDrag: WaveDrag | null = null;
  let lastSeekFrame: number | null = null;

  function frameAt(el: HTMLElement, clientX: number): number {
    const rect = el.getBoundingClientRect();
    const r = rect.width > 0 ? Math.max(0, Math.min(1, (clientX - rect.left) / rect.width)) : 0;
    return Math.round(r * controller.totalFrames);
  }
  function seekWave(frame: number) {
    if (!audioSeekable) return;
    if (frame === lastSeekFrame && mediaEl && Math.round(mediaEl.currentTime * detectedFps) === frame) return;
    lastSeekFrame = frame;
    seekToFrame(frame);
    if (controller.totalFrames > 0) progressPct = (controller.currentFrame / controller.totalFrames) * 100;
  }
  function setLoopSpan(a: number, b: number) {
    controller.loopIn = Math.min(a, b);
    controller.loopOut = Math.max(a, b);
  }
  function onWavePointerDown(e: PointerEvent) {
    // The canvas below toggles play and pans on a press; never for the strip.
    e.stopPropagation();
    if (!audioSeekable || !e.isPrimary || e.button !== 0 || waveDrag) return;
    const el = e.currentTarget as HTMLElement;
    try {
      el.setPointerCapture(e.pointerId);
    } catch {
      return;
    }
    e.preventDefault();
    el.focus({ preventScroll: true });
    const f = frameAt(el, e.clientX);
    waveDrag = { pointerId: e.pointerId, loop: e.shiftKey, startFrame: f, pendingFrame: null, raf: null };
    if (e.shiftKey) setLoopSpan(f, f);
    else seekWave(f);
  }
  function onWavePointerMove(e: PointerEvent) {
    const d = waveDrag;
    if (!d || e.pointerId !== d.pointerId) return;
    const f = frameAt(e.currentTarget as HTMLElement, e.clientX);
    if (d.loop) {
      setLoopSpan(d.startFrame, f);
      return;
    }
    d.pendingFrame = f;
    if (d.raf === null) {
      d.raf = requestAnimationFrame(() => {
        d.raf = null;
        if (waveDrag !== d || d.pendingFrame === null) return;
        const p = d.pendingFrame;
        d.pendingFrame = null;
        seekWave(p);
      });
    }
  }
  function endWaveDrag(e: PointerEvent, commit: boolean) {
    const d = waveDrag;
    if (!d || e.pointerId !== d.pointerId) return;
    waveDrag = null;
    if (d.raf !== null) cancelAnimationFrame(d.raf);
    const el = e.currentTarget as HTMLElement;
    if (d.loop) {
      // A shift-click without a real drag (< 1% of the track) is not a loop.
      const total = controller.totalFrames;
      if (controller.loopIn !== null && controller.loopOut !== null
        && controller.loopOut - controller.loopIn < Math.max(1, total / 100)) {
        controller.loopIn = null;
        controller.loopOut = null;
      }
    } else if (commit) {
      seekWave(frameAt(el, e.clientX));
    }
    try {
      if (el.hasPointerCapture(e.pointerId)) el.releasePointerCapture(e.pointerId);
    } catch { /* ignore */ }
  }
  function onWaveKeydown(e: KeyboardEvent) {
    if (!audioSeekable) return;
    if (e.key === 'Home' || e.key === 'End') {
      e.preventDefault();
      e.stopPropagation();
      seekWave(e.key === 'Home' ? 0 : controller.totalFrames);
    }
  }

  function setWaveformZoom(next: number, anchorRatio: number | null, anchorClientX: number | null) {
    const prev = waveformZoom;
    const z = Math.max(WAVEFORM_ZOOM_MIN, Math.min(WAVEFORM_ZOOM_MAX, next));
    waveformZoom = z;
    if (prev === z) return;
    requestAnimationFrame(() => {
      if (!waveScrollEl) return;
      const w = waveScrollEl.clientWidth;
      const ratio = anchorRatio ?? progressPct / 100;
      const local = anchorClientX !== null ? anchorClientX - waveScrollEl.getBoundingClientRect().left : w / 2;
      waveScrollEl.scrollLeft = Math.max(0, ratio * w * z - local);
    });
  }
  function onWaveformWheel(e: WheelEvent) {
    // Ctrl/Cmd + wheel = horizontal zoom around the pointer. A bare wheel
    // falls through to the shell's step scrub, the same model as video.
    if (!(e.ctrlKey || e.metaKey)) return;
    e.preventDefault();
    e.stopPropagation();
    const rect = (e.currentTarget as HTMLElement).getBoundingClientRect();
    const ratio = rect.width > 0 ? Math.max(0, Math.min(1, (e.clientX - rect.left) / rect.width)) : 0;
    setWaveformZoom(waveformZoom * (e.deltaY > 0 ? 0.8 : 1.25), ratio, e.clientX);
  }

  // Auto-scroll: keep the playhead visible inside the scroll viewport
  // when zoomed. Triggers when the playhead is about to leave the
  // visible band (gives a 15% headroom on either side so we're not
  // ping-ponging on every pixel).
  $effect(() => {
    if (!isAudio || !waveScrollEl || waveformZoom <= 1 || waveDrag) return;
    const viewportW = waveScrollEl.clientWidth;
    const innerW = viewportW * waveformZoom;
    const playheadX = (progressPct / 100) * innerW;
    const left = waveScrollEl.scrollLeft;
    const right = left + viewportW;
    const margin = viewportW * 0.15;
    if (playheadX < left + margin) {
      waveScrollEl.scrollLeft = Math.max(0, playheadX - margin);
    } else if (playheadX > right - margin) {
      waveScrollEl.scrollLeft = Math.min(innerW - viewportW, playheadX - viewportW + margin);
    }
  });

  function resetWaveformZoom() {
    waveformZoom = 1;
    if (waveScrollEl) waveScrollEl.scrollLeft = 0;
  }
  const captionsShown = $derived(!!controller.captions?.enabled);
  let coverFailed = $state(false);
</script>

{#if isAudio}
  <!--
    Audio surface (#1834), top to bottom:
      1. Cover art backdrop (only with a cover): dimmed + blurred fill.
      2. Info: the cover itself beside the track title and artist, laid
         out together and centred in the space above the strip. It makes
         room at the bottom while captions show (the shell draws them
         just above the strip).
      3. The seek strip: its own controls row (loop hint, zoom − / + and
         reset, outside the scroll area so nothing pushes the waveform),
         then the one audio seek slider, waveform or plain rail.
      4. <audio> element (sr-only): the actual playback; invisible.
    The strip's height is AUDIO_STRIP_HEIGHT, or the compact one on a short
    canvas; the shell measures it to keep captions above, so they never meet.
  -->
  <div class="relative flex h-full w-full flex-col overflow-hidden bg-black" bind:clientHeight={audioBodyH} data-testid="audio-body">
    {#if showCover && !coverFailed}
      <img
        src={coverUrl}
        alt=""
        aria-hidden="true"
        class="pointer-events-none absolute inset-0 h-full w-full object-cover opacity-40 blur-md"
        onerror={() => (coverFailed = true)}
      />
      <div class="pointer-events-none absolute inset-0 bg-gradient-to-b from-black/40 via-black/20 to-black/70"></div>
    {/if}

    <!-- No room at all for the title (a very short canvas): the strip
         takes the whole body; the header still names the asset. -->
    {#if !(stripCompact && audioBodyH < AUDIO_INFO_MIN)}
    <div
      class={`pointer-events-none relative z-10 flex min-h-0 flex-1 items-center justify-center gap-4 overflow-hidden px-4 pt-3 ${captionsShown ? 'pb-16' : 'pb-3'}`}
      data-testid="audio-info"
    >
      {#if showCover && !coverFailed}
        <img
          src={coverUrl}
          alt={displayAlbum || displayTitle}
          class="aspect-square h-full max-h-48 w-auto max-w-[40%] shrink-0 rounded-md object-cover shadow-2xl"
          data-testid="audio-cover"
          onerror={() => (coverFailed = true)}
        />
      {/if}
      <div class="min-w-0 max-w-[min(640px,100%)] rounded-md bg-black/55 px-4 py-2 backdrop-blur-sm" data-testid="audio-title">
        <div class="truncate text-lg font-semibold text-white sm:text-2xl">
          {displayTitle || '(untitled)'}
        </div>
        {#if displayArtist || displayAlbum}
          <div class="mt-0.5 truncate text-sm text-white/70">
            {displayArtist}
            {#if displayArtist && displayAlbum} · {/if}
            {displayAlbum}
          </div>
        {/if}
      </div>
    </div>
    {:else}
      <div class="min-h-0 flex-1"></div>
    {/if}

    <!-- The seek strip. Presses here never reach the canvas below (play
         toggle, pan, double-click). -->
    <!-- svelte-ignore a11y_no_static_element_interactions -->
    <div
      class="relative z-20 flex shrink-0 flex-col border-t border-white/10 bg-black/40"
      style:height={stripCompact ? AUDIO_STRIP_COMPACT : AUDIO_STRIP_HEIGHT}
      onmousedown={(e) => e.stopPropagation()}
      ondblclick={(e) => e.stopPropagation()}
      data-audio-strip
      data-compact={stripCompact ? 'true' : undefined}
      data-testid="audio-strip"
    >
      {#if !stripCompact}
      <div class="flex h-7 shrink-0 items-center justify-end gap-1 px-2 text-[11px] text-white/70" data-testid="audio-strip-controls">
        <span class="mr-auto hidden truncate sm:inline" id="audio-seek-hint-{asset.id}">{t('viewer_menu.audio_seek_hint')}</span>
        <button
          type="button"
          onclick={() => setWaveformZoom(waveformZoom / 1.5, null, null)}
          disabled={waveformZoom <= WAVEFORM_ZOOM_MIN}
          class="inline-flex h-6 w-6 items-center justify-center rounded hover:bg-white/10 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-40"
          title={t('viewer_menu.audio_zoom_out')}
          aria-label={t('viewer_menu.audio_zoom_out')}
          data-testid="audio-zoom-out"
        >−</button>
        <span class="min-w-[2.5rem] text-center font-mono tabular-nums" data-testid="audio-zoom-level">{waveformZoom.toFixed(1)}×</span>
        <button
          type="button"
          onclick={() => setWaveformZoom(waveformZoom * 1.5, null, null)}
          disabled={waveformZoom >= WAVEFORM_ZOOM_MAX}
          class="inline-flex h-6 w-6 items-center justify-center rounded hover:bg-white/10 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-40"
          title={t('viewer_menu.audio_zoom_in')}
          aria-label={t('viewer_menu.audio_zoom_in')}
          data-testid="audio-zoom-in"
        >+</button>
        <button
          type="button"
          onclick={resetWaveformZoom}
          disabled={waveformZoom <= WAVEFORM_ZOOM_MIN}
          class="inline-flex h-6 items-center justify-center rounded px-1.5 hover:bg-white/10 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-40"
          title={t('viewer_menu.audio_zoom_reset')}
          data-testid="audio-zoom-reset"
        >{t('viewer_menu.audio_zoom_reset')}</button>
      </div>
      {/if}
      <div
        bind:this={waveScrollEl}
        class="relative min-h-0 flex-1 overflow-x-auto overflow-y-hidden select-none"
        style:scrollbar-width="thin"
      >
        <!-- The one audio seek control: a slider while the duration is
             known, an inert progress bar until then. -->
        <!-- svelte-ignore a11y_no_noninteractive_tabindex, a11y_no_noninteractive_element_interactions -->
        <div
          class={`relative h-full touch-pan-y ${audioSeekable ? 'cursor-pointer' : 'cursor-default'}`}
          style:width={`${100 * waveformZoom}%`}
          role={audioSeekable ? 'slider' : 'progressbar'}
          aria-label={t('viewer_menu.audio_position')}
          aria-describedby={stripCompact ? undefined : `audio-seek-hint-${asset.id}`}
          aria-disabled={audioSeekable ? undefined : 'true'}
          aria-valuemin={audioSeekable ? 0 : undefined}
          aria-valuemax={audioSeekable ? controller.totalFrames / controller.fps : undefined}
          aria-valuenow={audioSeekable ? Math.round(controller.currentFrame) / controller.fps : undefined}
          aria-valuetext={audioSeekable
            ? t('viewer_menu.scrub_position', {
                position: controller.formatAnchor(controller.currentFrame),
                duration: controller.formatAnchor(controller.totalFrames),
              })
            : undefined}
          tabindex={audioSeekable ? 0 : -1}
          data-testid="audio-seek"
          data-surface={waveStatus === 'ready' ? 'waveform' : 'rail'}
          onpointerdown={onWavePointerDown}
          onpointermove={onWavePointerMove}
          onpointerup={(e) => endWaveDrag(e, true)}
          onpointercancel={(e) => endWaveDrag(e, false)}
          onlostpointercapture={(e) => endWaveDrag(e, false)}
          onkeydown={onWaveKeydown}
          onwheel={onWaveformWheel}
        >
          {#if waveStatus === 'ready' && waveObjectUrl}
            <!-- Unplayed: muted, masked to the waveform, right of the playhead. -->
            <div
              class="pointer-events-none absolute inset-0 bg-fg-muted/45"
              style:-webkit-mask-image="url({waveObjectUrl})"
              style:mask-image="url({waveObjectUrl})"
              style:-webkit-mask-size="100% 100%"
              style:mask-size="100% 100%"
              style:-webkit-mask-repeat="no-repeat"
              style:mask-repeat="no-repeat"
              style:-webkit-mask-mode="alpha"
              style:mask-mode="alpha"
              style:clip-path={`inset(0 0 0 ${progressPct}%)`}
            ></div>
            <!-- Played: accent, same mask, left of the playhead. -->
            <div
              class="pointer-events-none absolute inset-0 bg-accent"
              style:-webkit-mask-image="url({waveObjectUrl})"
              style:mask-image="url({waveObjectUrl})"
              style:-webkit-mask-size="100% 100%"
              style:mask-size="100% 100%"
              style:-webkit-mask-repeat="no-repeat"
              style:mask-repeat="no-repeat"
              style:-webkit-mask-mode="alpha"
              style:mask-mode="alpha"
              style:clip-path={`inset(0 ${100 - progressPct}% 0 0)`}
            ></div>
          {:else}
            <!-- Plain rail: waveform pending, missing or unreadable. -->
            <div class="pointer-events-none absolute inset-x-0 top-1/2 h-2 -translate-y-1/2 rounded-full bg-fg-muted/35" data-testid="audio-rail-track">
              <div class="h-full rounded-full bg-accent" style:width={`${progressPct}%`}></div>
            </div>
          {/if}

          <!-- Loop band: between loop in and out. -->
          {#if hasLoop}
            <div
              class="pointer-events-none absolute top-0 bottom-0 bg-yellow-400/20 ring-1 ring-yellow-400/60"
              style:left={`${loopInPct}%`}
              style:width={`${loopOutPct - loopInPct}%`}
              data-testid="audio-loop-band"
            ></div>
          {/if}

          <!-- Playhead. -->
          <div
            class="pointer-events-none absolute top-0 bottom-0 w-0.5 -translate-x-1/2 bg-white shadow-[0_0_6px_2px_rgba(255,255,255,0.45)]"
            style:left={`${progressPct}%`}
            data-testid="audio-playhead"
          ></div>
        </div>
      </div>
    </div>

    <!-- Actual playback. sr-only keeps the element interactable to
         assistive tech but visually hidden; the shell drives it via
         the installed controller transport. -->
    <audio
      bind:this={mediaEl}
      onloadedmetadata={onLoadedMetadata}
      ondurationchange={applyDuration}
      preload="metadata"
      class="sr-only"
    >
      {#each subtitleTracks as track (`${track.index}:${track.variant_key ?? ''}`)}
        {#if track.variant_key}
          <track
            kind="subtitles"
            src={track.variant_key.startsWith('__top:')
              ? `/api/v1/storage/objects/${track.variant_key.slice(6)}`
              : `/api/v1/assets/${asset.id}/variants/${track.variant_key}`}
            srclang={track.lang ?? 'en'}
            label={track.title ?? track.lang ?? `Track ${track.index}`}
          />
        {/if}
      {/each}
    </audio>
  </div>
{:else}
  <!-- Video surface — the shell wraps us with its pan/zoom transform
       and HUD, so the markup stays minimal: a sized <video> element
       that fills the canvas. -->
  <div class="relative h-full w-full">
  <video
    bind:this={mediaEl}
    class="max-h-full max-w-full"
    style="width: 100%; height: 100%; object-fit: contain;"
    onloadedmetadata={onLoadedMetadata}
    ondurationchange={applyDuration}
    preload="metadata"
    playsinline
  >
    <track kind="metadata" src={spriteVtt} default />
    {#each subtitleTracks as track (`${track.index}:${track.variant_key ?? ''}`)}
      {#if track.variant_key}
        <track
          kind="subtitles"
          src={track.variant_key.startsWith('__top:')
            ? `/api/v1/storage/objects/${track.variant_key.slice(6)}`
            : `/api/v1/assets/${asset.id}/variants/${track.variant_key}`}
          srclang={track.lang ?? 'en'}
          label={track.title ?? track.lang ?? `Track ${track.index}`}
        />
      {/if}
    {/each}
  </video>
  <!-- Frame review (#729): a passive layer over the video, shown only
       while it holds a confirmed original frame of THIS file. -->
  <canvas
    bind:this={reviewCanvas}
    aria-hidden="true"
    class="pointer-events-none absolute inset-0 h-full w-full"
    class:hidden={!reviewShown}
    style="object-fit: contain;"
    data-testid="viewer-frame-canvas"
  ></canvas>
  </div>
{/if}
