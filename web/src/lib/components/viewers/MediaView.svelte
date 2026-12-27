<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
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

  import { onMount, onDestroy, tick as svelteTick } from 'svelte';
  import { api } from '$api/client';
  import type { CaptionsCapability, TimelineAddressing, ViewAsset, ViewController, ViewSubtitleTrack } from './controller';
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
      return {
        vol: v !== null ? Math.max(0, Math.min(1, +v)) : 1,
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
    mediaEl?.play().catch(() => { /* autoplay policy gate; user can recover via play btn */ });
  }
  function pause() { mediaEl?.pause(); }
  function togglePlay() {
    if (!mediaEl) return;
    if (mediaEl.paused) play(); else pause();
  }
  function seekToFrame(frame: number) {
    if (!mediaEl) return;
    const f = Math.max(0, Math.min(controller.totalFrames, frame));
    mediaEl.currentTime = f / detectedFps;
    controller.currentFrame = f;
  }
  function stepFrames(n: number) {
    pause();
    // Step from the element's own position, not controller.currentFrame:
    // that is written by the frame-presented callback, which can land
    // AFTER a seek with the previous frame's time and drag a quick second
    // step back to where the first one started. currentTime reflects a
    // seek as soon as it is set.
    const base = mediaEl ? Math.round(mediaEl.currentTime * detectedFps) : controller.currentFrame;
    seekToFrame(base + n);
  }
  // Mute (#1830): flips the element's own `muted`. The volume is left as
  // it is, so unmuting returns to the remembered level; volumechange
  // persists both (VOL_KEY / MUTE_KEY) and mirrors them to the controller.
  function toggleMute() {
    if (!mediaEl) return;
    mediaEl.muted = !mediaEl.muted;
  }
  function setRate(r: number) {
    if (!mediaEl) return;
    mediaEl.playbackRate = r;
    controller.rate = r;
  }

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
    controller.mute = { muted: mediaEl.muted, toggle: toggleMute };
    mediaEl.autoplay = true;
    (mediaEl as HTMLVideoElement).playsInline = true;
    if (!isAudio) {
      (mediaEl as HTMLVideoElement).poster = posterUrl;
    }

    mediaEl.addEventListener('play', () => (controller.playing = true));
    mediaEl.addEventListener('pause', () => (controller.playing = false));
    mediaEl.addEventListener('volumechange', () => {
      if (!mediaEl) return;
      if (controller.mute) controller.mute.muted = mediaEl.muted;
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
      if (useHLS && (mediaEl as HTMLVideoElement).canPlayType('application/vnd.apple.mpegurl')) {
        mediaEl.src = masterUrl;
        mediaEl.addEventListener('loadedmetadata', () => play(), { once: true });
      } else if (useHLS) {
        try {
          const mod = await import('hls.js');
          const Hls = mod.default;
          if (Hls.isSupported()) {
            hls = new Hls({ enableWorker: true, lowLatencyMode: false });
            hls.loadSource(masterUrl);
            hls.attachMedia(mediaEl);
            hls.on(Hls.Events.MANIFEST_PARSED, () => play());
            hls.on(Hls.Events.ERROR, (_e: unknown, data: any) => {
              if (data?.fatal) {
                try { hls?.destroy(); } catch { /* ignore */ }
                hls = null;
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
        if (addressing === 'time') {
          // Time-addressed video (#1836): progress is the element's live
          // position. A presented-frame callback can arrive late, carrying
          // the time of a frame from BEFORE the latest seek (a held drag,
          // a release); writing that would jump the playhead, HUD and
          // slider backwards while the media is already at the target.
          controller.currentFrame = toUnits(el.currentTime);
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
        controller.currentFrame = toUnits(t);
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
    teardownCaptions();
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
    controller.currentFrame = toUnits(mediaEl.currentTime);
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

  // ── Audio waveform interactions ──────────────────────────────────
  //
  //   plain click          → seek to that x position (+ play if paused)
  //   shift + drag         → set loop region (in/out clamped to range)
  //   wheel + Ctrl/Meta    → horizontal zoom (1× ↔ 16×); centered on
  //                          the pointer so the user can drill into a
  //                          specific moment without losing their place
  //   wheel (no modifier)  → falls through to the shell's per-frame
  //                          scrub (controller.stepFrames via AssetViewer
  //                          onCanvasWheel), so audio gets the same
  //                          mouse-wheel scrub video has
  //
  // All three are gated on the audio element actually having loaded
  // duration data; before then we no-op rather than seek to NaN.

  function ratioFromEvent(e: MouseEvent): number {
    const inner = (e.currentTarget as HTMLElement);
    const rect = inner.getBoundingClientRect();
    return Math.max(0, Math.min(1, (e.clientX - rect.left) / rect.width));
  }

  function onWaveformMouseDown(e: MouseEvent) {
    if (!mediaEl) return;
    // Stop the shell from interpreting this as a canvas click-to-
    // toggle-play (AssetViewer's mousedown handler defers a togglePlay
    // for any mousedown on a timeline kind).
    e.stopPropagation();
    const dur = mediaEl.duration;
    if (!Number.isFinite(dur) || dur <= 0) return;

    if (e.shiftKey) {
      // Shift-drag = mark loop region. Start a drag tracker that
      // updates loopIn/loopOut as the user drags; commit on mouseup.
      e.preventDefault();
      const inner = e.currentTarget as HTMLElement;
      const rect = inner.getBoundingClientRect();
      const total = controller.totalFrames;
      const startRatio = Math.max(0, Math.min(1, (e.clientX - rect.left) / rect.width));
      const startFrame = Math.round(startRatio * total);
      controller.loopIn = startFrame;
      controller.loopOut = startFrame;
      const move = (mv: MouseEvent) => {
        const r = Math.max(0, Math.min(1, (mv.clientX - rect.left) / rect.width));
        const f = Math.round(r * total);
        // Always keep loopIn ≤ loopOut so the enforcer's "if past out
        // jump to in" stays sensible no matter which direction the
        // user dragged.
        if (f < startFrame) {
          controller.loopIn = f;
          controller.loopOut = startFrame;
        } else {
          controller.loopIn = startFrame;
          controller.loopOut = f;
        }
      };
      const up = () => {
        window.removeEventListener('mousemove', move);
        window.removeEventListener('mouseup', up);
        // Tiny drags (< 1% of the track) are almost always misclicks
        // — the user shift-clicked without intending to drag. Clear
        // the loop in that case so they don't get stuck in a 0-second
        // loop.
        if (controller.loopIn !== null
          && controller.loopOut !== null
          && (controller.loopOut - controller.loopIn) < Math.max(1, total / 100)) {
          controller.loopIn = null;
          controller.loopOut = null;
        }
      };
      window.addEventListener('mousemove', move);
      window.addEventListener('mouseup', up);
      return;
    }

    // Plain click → seek. Respect the prior play/pause state — if the
    // user paused, the click should land them at a new position
    // *paused*, not yank them back into playback. (Earlier this
    // auto-played on click; user feedback called it out as wrong.)
    const r = ratioFromEvent(e);
    mediaEl.currentTime = r * dur;
  }

  function onWaveformWheel(e: WheelEvent) {
    // Ctrl/Cmd + wheel = horizontal zoom. Bare wheel falls through to
    // the shell's onCanvasWheel which scrubs the timeline a frame at
    // a time — same mental model as video.
    if (!(e.ctrlKey || e.metaKey)) return;
    e.preventDefault();
    e.stopPropagation();
    if (!waveScrollEl) return;
    const inner = e.currentTarget as HTMLElement;
    const innerRect = inner.getBoundingClientRect();
    // Where the pointer sits in track-percent terms (0–1) before zoom.
    const pointerRatio = Math.max(0, Math.min(1,
      (e.clientX - innerRect.left) / innerRect.width));
    const prevZoom = waveformZoom;
    const next = Math.max(WAVEFORM_ZOOM_MIN,
      Math.min(WAVEFORM_ZOOM_MAX,
        waveformZoom * (e.deltaY > 0 ? 0.8 : 1.25)));
    waveformZoom = next;
    if (prevZoom === next) return;
    // After zooming, keep the pointer's track-position anchored under
    // the cursor: scroll so the same track-percent stays at the same
    // viewport-x. This is the same arithmetic image zoom uses.
    requestAnimationFrame(() => {
      if (!waveScrollEl) return;
      const containerW = waveScrollEl.clientWidth;
      const newInnerW = containerW * next;
      const pointerLocal = e.clientX - waveScrollEl.getBoundingClientRect().left;
      waveScrollEl.scrollLeft = (pointerRatio * newInnerW) - pointerLocal;
    });
  }

  // Auto-scroll: keep the playhead visible inside the scroll viewport
  // when zoomed. Triggers when the playhead is about to leave the
  // visible band (gives a 15% headroom on either side so we're not
  // ping-ponging on every pixel).
  $effect(() => {
    if (!isAudio || !waveScrollEl || waveformZoom <= 1) return;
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
</script>

{#if isAudio}
  <!--
    Audio surface — the "video" is the waveform. Layering top-to-bottom:
      1. Cover art backdrop (z-0): dimmed + blurred fill so the
         waveform reads on top.
      2. Vignette (z-0): subtle gradient so neither pure-white nor
         pure-black covers wash the waveform out.
      3. Title card (z-20): centered name/artist/album block. Pointer-
         events-none so clicks fall through to the waveform.
      4. Waveform (z-30): full-width clickable seek surface at the
         bottom. Two stacked CSS-masked divs — "played" (accent) and
         "unplayed" (muted) — clip-pathed at progressPct. Shared
         waveform PNG as the alpha mask.
      5. <audio> element (sr-only): the actual playback; invisible.
  -->
  <div class="relative h-full w-full overflow-hidden bg-black">
    {#if showCover}
      <img
        src={coverUrl}
        alt={displayAlbum || displayTitle}
        class="absolute inset-0 h-full w-full object-cover opacity-50 blur-sm"
        loading="lazy"
        onerror={(e) => { (e.currentTarget as HTMLImageElement).style.display = 'none'; }}
      />
      <div class="absolute inset-0 bg-gradient-to-b from-black/40 via-black/20 to-black/60"></div>
    {/if}

    <!-- Centered title card. Pointer-events-none so the audio surface
         remains clickable beneath it. -->
    <div class="pointer-events-none absolute inset-x-0 top-1/2 z-20 -translate-y-1/2 px-6 text-center">
      {#if showCover}
        <img
          src={coverUrl}
          alt=""
          class="mx-auto mb-4 max-h-[40vh] max-w-[40vh] rounded-md object-contain shadow-2xl"
          loading="lazy"
          onerror={(e) => { (e.currentTarget as HTMLImageElement).style.display = 'none'; }}
        />
      {/if}
      <div class="mx-auto inline-block max-w-[min(640px,90%)] rounded-md bg-black/55 px-6 py-3 backdrop-blur-sm">
        <div class="truncate text-2xl font-semibold text-white">
          {displayTitle || '(untitled)'}
        </div>
        {#if displayArtist || displayAlbum}
          <div class="mt-1 truncate text-sm text-white/70">
            {displayArtist}
            {#if displayArtist && displayAlbum} — {/if}
            {displayAlbum}
          </div>
        {/if}
      </div>
    </div>

    <!-- Waveform bottom strip — outer container scrolls horizontally
         when the inner waveform is zoomed beyond 1×. All masked
         layers (played / unplayed / loop band / playhead) live on
         the same zoomable inner so they stay perfectly aligned. -->
    <div
      bind:this={waveScrollEl}
      class="absolute inset-x-0 bottom-0 z-30 h-[18vh] overflow-x-auto overflow-y-hidden select-none"
      style:scrollbar-width="thin"
    >
      <!-- Zoom-reset chip — only visible when zoomed; sits inside
           the scroll viewport so it's not pushed off when zoomed in.
           Fixed-position relative to the viewport via sticky. -->
      {#if waveformZoom > 1}
        <button
          type="button"
          onclick={resetWaveformZoom}
          onmousedown={(e) => e.stopPropagation()}
          class="sticky left-2 top-2 z-50 inline-flex items-center gap-1 rounded bg-black/70 px-2 py-0.5 text-[10px] font-mono text-white/90 hover:bg-black/90"
          title="Reset waveform zoom (Ctrl/Cmd + Wheel to zoom)"
        >
          {waveformZoom.toFixed(1)}× — reset
        </button>
      {/if}

      <!-- svelte-ignore a11y_click_events_have_key_events a11y_no_static_element_interactions -->
      <div
        class="relative h-full cursor-pointer"
        style:width={`${100 * waveformZoom}%`}
        onmousedown={onWaveformMouseDown}
        onwheel={onWaveformWheel}
        role="slider"
        aria-label="Audio scrubber (shift-drag to set loop region; Ctrl/Cmd + wheel to zoom)"
        aria-valuemin={0}
        aria-valuemax={100}
        aria-valuenow={Math.round(progressPct)}
        tabindex="0"
      >
        <!-- Unplayed: muted gray, masked to the waveform shape,
             clipped to the *right* of the playhead. -->
        <div
          class="absolute inset-0 bg-fg-muted/40"
          style:-webkit-mask-image="url({waveUrl})"
          style:mask-image="url({waveUrl})"
          style:-webkit-mask-size="100% 100%"
          style:mask-size="100% 100%"
          style:-webkit-mask-repeat="no-repeat"
          style:mask-repeat="no-repeat"
          style:-webkit-mask-mode="alpha"
          style:mask-mode="alpha"
          style:clip-path={`inset(0 0 0 ${progressPct}%)`}
        ></div>
        <!-- Played: accent, same mask, clipped to the *left* of the
             playhead. -->
        <div
          class="absolute inset-0 bg-accent"
          style:-webkit-mask-image="url({waveUrl})"
          style:mask-image="url({waveUrl})"
          style:-webkit-mask-size="100% 100%"
          style:mask-size="100% 100%"
          style:-webkit-mask-repeat="no-repeat"
          style:mask-repeat="no-repeat"
          style:-webkit-mask-mode="alpha"
          style:mask-mode="alpha"
          style:clip-path={`inset(0 ${100 - progressPct}% 0 0)`}
        ></div>

        <!-- Loop region band — translucent yellow between loop in /
             out, with thin vertical markers at the boundaries.
             Pointer-events-none so the user can still click + drag
             through it to seek or re-mark. -->
        {#if hasLoop}
          <div
            class="pointer-events-none absolute top-0 bottom-0 bg-yellow-400/20 ring-1 ring-yellow-400/60"
            style:left={`${loopInPct}%`}
            style:width={`${loopOutPct - loopInPct}%`}
          ></div>
          <div
            class="pointer-events-none absolute top-0 bottom-0 w-px bg-yellow-300"
            style:left={`${loopInPct}%`}
          ></div>
          <div
            class="pointer-events-none absolute top-0 bottom-0 w-px bg-yellow-300"
            style:left={`${loopOutPct}%`}
          ></div>
        {/if}

        <!-- Playhead bar — precise visual cue regardless of how much
             is played. -->
        <div
          class="pointer-events-none absolute top-0 bottom-0 w-0.5 bg-white/90 shadow-[0_0_6px_2px_rgba(255,255,255,0.45)]"
          style:left={`${progressPct}%`}
        ></div>
      </div>
    </div>

    <!-- Tiny help text below the waveform: shift-drag + zoom hint.
         Only visible until the user has interacted with either; we
         don't have telemetry of that yet, so leave it always-on for
         now (it's small + faint). -->
    <div class="pointer-events-none absolute bottom-[19vh] right-3 z-30 rounded bg-black/55 px-2 py-0.5 text-[10px] text-white/60">
      ⇧-drag = loop · Ctrl/⌘ + wheel = zoom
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
{/if}
