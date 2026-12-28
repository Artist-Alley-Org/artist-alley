// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Shared contract between AssetViewer (the shell that owns chrome
// like the HUD, scrubber, transport bar, fullscreen, hotkeys,
// pan+zoom, and — later — annotations + presentation room) and the
// per-asset-kind view bodies (VideoView, ImageView, PDFView, …).
//
// The "anchor" concept is the unifying primitive: every asset kind
// has a position you can scrub to.
//
//   image  — no anchor (single static frame)
//   video  — frame number
//   pdf    — page number
//   audio  — seconds
//   3d     — camera + time-on-track (later)
//   seq    — frame index over the image-sequence
//
// View bodies write into the controller as their internal state
// advances; the shell reads from it to render HUD + transport. Each
// view body also installs the transport actions (play / seek /
// stepFrames / …) so the shell can call them without knowing what
// kind of asset is mounted.

import type { components } from '$api/schema';

export type ViewKind =
  | 'image'
  | 'video'
  | 'pdf'
  | 'audio'
  | 'sequence'
  | 'font'
  | 'sprite'
  | '3d'
  | 'ebook'
  | 'doc'
  | 'audiobook'
  | 'archive'
  | 'placeholder';

// ViewAsset is the trimmed asset shape every view body accepts as
// its `asset` prop. Hoisted here so AssetViewer + each per-kind
// body reference one canonical type — historically each viewer
// declared its own local `Asset` interface, which made TypeScript
// reject the prop binding with "Type 'Asset' is not assignable to
// type 'Asset'. Two different types with this name exist" whenever
// one of them drifted (the host adding `metadata`, an AudioView
// adding narrower tag types, etc).
//
// Keep this shape loose — view bodies that need richer per-kind
// metadata read it out of `metadata` (a JSONB blob the backend
// stamps via preview workers) under their own namespace, e.g.
// AudioView reads asset.metadata?.audio.
/** One uploaded subtitle track, as the Asset schema carries it (#1830). */
export type ViewSubtitleTrack = components['schemas']['SubtitleTrack'];

export interface ViewAsset {
  id: string;
  title?: string | null;
  file_extension?: string | null;
  file_hash?: string | null;
  /** Server-computed: a servable `col` variant exists for this caller
   *  (ADR 0064). Views gate byte requests on it so a gated / preview-less
   *  asset shows a placeholder rather than 404-ing (#471). */
  preview_available?: boolean;
  /** The Asset schema's post-upload pipeline state (#1828). `pending`
   *  means background jobs (variants, extraction) are still running; the
   *  original may already be served. The ONLY signal for a "preparing"
   *  message: a missing preview on its own is not evidence that one is
   *  being made. Optional, because a host that does not map it leaves
   *  it undefined, which reads as "no job known". */
  processing_status?: 'pending' | 'ready' | 'failed' | null;
  /** #1831 — documented Asset detail fields the standalone Details body
   *  shows when the API sends them. All optional and never defaulted: an
   *  absent value is omitted, not guessed. `current_version` is present
   *  only for a local asset with a file; `original_basename` is the
   *  write-once ingest name (untrusted, never a path); pixel sizes are
   *  the recorded SOURCE dimensions. */
  description?: string | null;
  current_version?: number | null;
  original_basename?: string | null;
  pixel_width?: number | null;
  pixel_height?: number | null;
  /** Numeric ref into the asset_types table. Overrides the
      extension-based kind detection when set — important for
      kinds whose extensions overlap with another bucket (a
      sprite atlas is a PNG; a texture is a PNG; only the
      asset_type can tell them apart at the viewer layer). */
  asset_type?: number | null;
  /** Asset-level JSONB. Per-kind view bodies read their own
      namespaced keys (audio, pdf, font, video, etc). */
  metadata?: Record<string, unknown> | null;
  /** #899 — true when the server withheld this asset's columns
   *  because the caller cannot open it. The payload then carries
   *  nothing but `id`, `restricted` and `owner_display_name`, so every
   *  field above is undefined and no byte-serving affordance should be
   *  offered: `/file`, `/download` and `/variants/*` all 404 for this
   *  caller, and a button that 404s is a button that should not have
   *  been drawn. */
  restricted?: boolean;
  /** #899 — the asset owner's display name, carried only alongside
   *  `restricted` so a placeholder can say whose work it is and #881
   *  can address the request. */
  owner_display_name?: string | null;
  /** The owner's user ref, present on a READABLE asset only (a
   *  withheld payload deliberately carries the name and not the ref —
   *  see the Asset schema).
   *
   *  #981 needs it because "may I delete this?" is a question about
   *  the ASSET's owner, and the hosts that surround a viewer answer a
   *  different one: PostHost knows who authored the post, which is not
   *  necessarily who owns each member. Gating the delete item on post
   *  authorship would both hide it from an owner whose asset someone
   *  else posted and show it to a post author over a member they do
   *  not own. Nullable in the schema — an unowned asset matches
   *  nobody. */
  owner_user_ref?: number | null;
  /** The maker's AI declaration for THIS asset (#1243, ADR 0094).
   *
   *  ⚠️ ABSENT/NULL MEANS UNDECLARED — nobody was asked — and it is NOT
   *  `'none'`. Both draw nothing, and they are different facts; see
   *  $lib/aiProvenance for why collapsing them lies for the artist.
   *
   *  ⭐ PER-ASSET, and that is what makes it belong on this type rather
   *  than on the host. A post carries a DERIVED post-level value that
   *  answers "does this contain AI?" over its whole contributor set, so
   *  in a mixed post the post says `generated` while the member beside
   *  the declared one says nothing. The viewer labels the file under the
   *  cursor, so it reads this — never the post's.
   *
   *  Not a permission (ADR 0094 §4): nothing about this value changes
   *  who receives the row, so unlike `restricted` it is present on every
   *  readable payload and needs no withholding discipline. */
  ai_provenance?: string | null;
  /** #1835 — server-computed for THIS caller: every configured preview
   *  rung exists for the asset and the caller may read it (see the Asset
   *  schema). Unlike `preview_available`, which promises only the cropped
   *  `col`, this is what licenses requesting a contain rung. Absent or
   *  false: no rung beyond `col` may be assumed. */
  ladder_available?: boolean | null;
  /** #1830 — the asset's uploaded WebVTT tracks, from the authorized
   *  `GET /assets/{id}` (the only response that attaches them; it never
   *  does on a withheld placeholder). `undefined` means NOT KNOWN for this
   *  payload, which is every post member, and lets the media body make
   *  one lookup for the member it mounts; `[]` means known: none. */
  subtitle_tracks?: ViewSubtitleTrack[];
}

// Per-kind review tools the shell renders in its right pane. Each
// group is optional — view bodies populate only what they support
// (ModelView fills the 3D set, ImageView could later fill a
// `zoomPresets` group, VideoView could expose audio/waveform toggles).
// The shell renders any group that's defined and skips the rest, so
// adding a new tool is "add to the interface + populate from the
// view body" without touching the panel layout.
export interface ViewTools {
  // ── Numeric controls — sliders. value is the live state the panel
  //    reads; set is the mutator the panel calls on drag.
  exposure?: ToolNumeric;
  envIntensity?: ToolNumeric;
  autoRotateSpeed?: ToolNumeric;

  // ── Toggles
  grid?: ToolToggle;
  axes?: ToolToggle;
  autoRotate?: ToolToggle;
  groundShadow?: ToolToggle;

  // ── Cycle (3-or-more-state buttons)
  wireframe?: ToolCycle<'off' | 'on' | 'overlay'>;

  // ── One-shot actions
  frameAll?: () => void;
  resetCamera?: () => void;

  // ── Camera presets (when supported). Closed enum so the shell can
  //    render the icons consistently.
  cameraPreset?: (preset: CameraPreset) => void;

  // ── Animations (3D + video). Populated when the asset has clips;
  //    the shell renders a clip selector + transport bar from this.
  animations?: AnimationState | null;
}

export type CameraPreset = 'front' | 'back' | 'top' | 'bottom' | 'left' | 'right' | 'iso';

export interface ToolNumeric {
  value: number;
  min: number;
  max: number;
  step?: number;
  label?: string;
  set: (v: number) => void;
}

export interface ToolToggle {
  enabled: boolean;
  toggle: () => void;
}

export interface ToolCycle<T extends string> {
  mode: T;
  options: readonly T[];
  cycle: () => void;
}

export interface AnimationClip {
  name: string;
  duration: number;
}

export interface AnimationState {
  clips: AnimationClip[];
  current: number;      // index into clips
  select: (idx: number) => void;
}

/**
 * How positions on a timeline are addressed (#729, ADR 0076).
 *
 *  - `'frames'`: the kind's own step unit. A document page, a sequence or
 *    3D frame, audio's synthetic 1 ms unit, and (once its timing is
 *    proven for the source being played) a video frame.
 *  - `'time'`: positions are media time only. A video plays in this mode
 *    until a later slice proves frame addressing for its playback path:
 *    the timeline still runs in `fps` units (TIME_UNITS_PER_SECOND, the
 *    same path audio uses), but there `fps` is an internal time base,
 *    never a frame rate. The UI shows elapsed time, never a frame index,
 *    a frame count or an FPS value, and steps are relative time seeks.
 */
export type TimelineAddressing = 'frames' | 'time';

/** The internal time base of a `'time'` timeline: 1 unit = 1 ms. */
export const TIME_UNITS_PER_SECOND = 1000;

/** Relative time seeks that stand in for frame steps on a `'time'`
 *  timeline. The same rule drives the keys (, . ← → J, and Shift for the
 *  long seek), the transport buttons, the canvas wheel and the shortcut
 *  legend. */
export const TIME_STEP_SHORT_S = 1;
export const TIME_STEP_LONG_S = 10;

/** A body's own relative seeks on a `'time'` timeline, in seconds (#1843).
 *  An audiobook skips back and forward by separately configured amounts
 *  and makes long skips of 30 s; without this a time timeline uses
 *  TIME_STEP_SHORT_S and TIME_STEP_LONG_S in both directions. */
export interface TimeSteps {
  back: number;
  forward: number;
  long: number;
}

/** The relative seek, in seconds, for one step back (-1) or forward (+1)
 *  on a `'time'` timeline. Labels and the seek itself both read this, so
 *  what a control says is what it does. */
export function timeStepSeconds(
  c: Partial<Pick<ViewController, 'timeSteps'>>,
  dir: 1 | -1,
  long: boolean,
): number {
  const s = c.timeSteps;
  if (s) return long ? s.long : dir < 0 ? s.back : s.forward;
  return long ? TIME_STEP_LONG_S : TIME_STEP_SHORT_S;
}

/** One step, in timeline units: a frame (or the kind's own unit) on a
 *  `'frames'` timeline, a short or long time seek on a `'time'` one.
 *  `dir` picks the direction's own amount where a body sets TimeSteps. */
export function stepUnits(
  c: Pick<ViewController, 'addressing' | 'fps'> & Partial<Pick<ViewController, 'timeSteps'>>,
  long: boolean,
  dir: 1 | -1 = 1,
): number {
  if (c.addressing === 'time') return timeStepSeconds(c, dir, long) * c.fps;
  return long ? 10 : 1;
}

/** Elapsed media time: M:SS.mmm, or H:MM:SS.mmm from one hour. */
export function formatElapsed(seconds: number): string {
  const totalMs = Math.max(0, Math.round((Number.isFinite(seconds) ? seconds : 0) * 1000));
  const ms = totalMs % 1000;
  const totalS = Math.floor(totalMs / 1000);
  const s = totalS % 60;
  const m = Math.floor(totalS / 60) % 60;
  const h = Math.floor(totalS / 3600);
  const pad = (n: number, w = 2) => n.toString().padStart(w, '0');
  const tail = `${pad(s)}.${pad(ms, 3)}`;
  return h > 0 ? `${h}:${pad(m)}:${tail}` : `${m}:${tail}`;
}

/**
 * Parse a typed elapsed time into seconds, or null when it is not one.
 * Accepted: plain seconds (`75`, `75.5`, `75.5s`), `m:ss` and `h:mm:ss`,
 * each with optional fractional seconds (`1:05.250`, `1:02:03.5`). A
 * comma also works as the decimal mark. Minutes and seconds after a
 * colon must be below 60, so `1:75` is rejected rather than guessed.
 */
export function parseElapsedTime(input: string): number | null {
  const s = input.trim().replace(',', '.');
  const plain = s.match(/^(\d+(?:\.\d+)?)\s*s?$/i);
  if (plain) return parseFloat(plain[1]);
  const colon = s.match(/^(?:(\d+):)?(\d+):(\d{1,2}(?:\.\d+)?)$/);
  if (!colon) return null;
  const h = colon[1] !== undefined ? parseInt(colon[1], 10) : 0;
  const m = parseInt(colon[2], 10);
  const sec = parseFloat(colon[3]);
  if (sec >= 60 || (colon[1] !== undefined && m >= 60)) return null;
  return h * 3600 + m * 60 + sec;
}

/** One selectable subtitle or captions track (#1830), in the order the
 *  body declared its native `<track>` elements. `id` is that position. */
export interface CaptionTrackOption {
  id: number;
  label: string;
  lang: string;
}

/** Captions (#1830), installed only by a body that owns a media element
 *  with at least one usable subtitles / captions `<track>`. The native
 *  tracks stay the source of truth: the body sets the chosen one to
 *  `hidden` (the rest `disabled`) and mirrors its active cues into `cue`
 *  as plain text, which the shell renders as the one caption overlay. */
export interface CaptionsCapability {
  tracks: CaptionTrackOption[];
  /** The chosen track's id; kept while captions are off. */
  selected: number;
  enabled: boolean;
  /** The chosen track's active cue text, '' when off or between cues. */
  cue: string;
  setEnabled: (on: boolean) => void;
  /** Choose a track and turn captions on. */
  select: (id: number) => void;
}

/** Exact original-frame review (#729, #1836). Offered only by a body that
 *  owns a plausible original MP4 video; null everywhere else, which is how
 *  the shell knows not to offer it. While `state` is 'active' the shell's
 *  step controls step SOURCE frames through `step`, and the readout shows
 *  `ordinal` (0-based) of `frameCount`, both set only after a frame has
 *  actually been decoded and painted. Time state (currentFrame, loop
 *  markers) stays in elapsed units. */
export interface FrameReviewCapability {
  state: 'off' | 'opening' | 'active' | 'unavailable';
  /** The last painted source frame (0-based); null until one is painted. */
  ordinal: number | null;
  /** The verified source frame count of THIS file once a session opened
   *  it; kept after leaving review (bounds for a typed frame), cleared for
   *  another file or after a refusal. */
  frameCount: number | null;
  enter: () => void;
  exit: () => void;
  /** Step by n source frames from the latest requested frame. */
  step: (n: number) => void;
  /** The exact session a pointer scrub binds to (#1836): set while a
   *  session is open, null otherwise. A scrub call naming any other
   *  session is ignored, so a late gesture never reaches a newer asset,
   *  file or session. */
  session: number | null;
  /** Exact pointer scrub (#1836): show the source frame whose interval
   *  holds `seconds` on the rail (0 and the rail's end clamp to the first
   *  and last frame). The latest call wins; nothing is painted or labelled
   *  until decoded, and the media clock is not seeked per call. Returns
   *  false when `session` is not the active exact session. */
  scrubTo: (seconds: number, session: number) => boolean;
  /** End an exact pointer scrub. `commit` (a release) keeps the final
   *  target and syncs the media clock once when it is confirmed; a cancel
   *  drops anything unconfirmed and stays on the last confirmed frame.
   *  Review stays open and paused either way. */
  endScrub: (commit: boolean, session: number) => void;
  /** Go to source frame `ordinal` (0-based), typed by the user (#729).
   *  Active review: the newest target, through the same producer as the
   *  pointer and steps. Otherwise opens exact review lazily with `ordinal`
   *  as its FIRST frame. Resolves with the outcome; `out_of_range` names the
   *  verified last frame, and nothing was painted or seeked. */
  goTo: (ordinal: number) => Promise<FrameGoToResult>;
}

/** The outcome of a typed frame request (#729). `superseded`: a newer
 *  request, Play, another asset or the end of the session took over. */
export type FrameGoToResult =
  | { kind: 'ok' }
  | { kind: 'out_of_range'; max: number }
  | { kind: 'unavailable' }
  | { kind: 'superseded' };

export interface ViewController {
  // Identity
  kind: ViewKind;
  // True for anything with a timeline (video / pdf / audio / seq /
  // animated-3d). False for plain images. Drives whether the
  // transport bar + scrubber render at all.
  hasTimeline: boolean;

  // How the timeline's units are presented and stepped. See
  // TimelineAddressing: `'time'` means no frame display at all.
  addressing: TimelineAddressing;

  // Timeline state
  totalFrames: number;       // total scrub units (frames, pages, seconds*fps)
  currentFrame: number;      // current position in the same units
  fps: number;               // playback rate of the timeline, in frames/sec
  duration: number;          // total seconds, when meaningful

  // Playback state
  playing: boolean;
  rate: number;              // playback speed; 1 = normal

  // Sprite-sheet scrub preview, when one exists for this asset.
  spritesUrl: string | null;
  spritesVttUrl: string | null;

  // Loop region in `currentFrame` units. Both null = no loop. Set
  // via the shell's I/O hotkeys, the transport bar's Loop in/out
  // buttons, or — for audio — a shift-drag on the waveform. The
  // shell's loop enforcer reads them every frame and seeks back to
  // loopIn when currentFrame passes loopOut. View bodies (MediaView)
  // can also write them so per-kind UIs stay in sync with the shell
  // (e.g. the audio waveform's drag-to-set-region gesture).
  loopIn: number | null;
  loopOut: number | null;

  // Transport — view bodies install real implementations on mount.
  play: () => void;
  pause: () => void;
  togglePlay: () => void;
  seekToFrame: (frame: number) => void;
  stepFrames: (n: number) => void;
  setRate: (r: number) => void;

  // Display helpers — the view body produces a HUD label since its
  // formatting differs (timecode vs page X / Y vs MM:SS).
  formatAnchor: (frame: number) => string;
  hudExtra: string;

  // Per-kind review tools. View bodies populate this on mount; the
  // shell's right pane reads from it when reviewMode is on. Null
  // means "no tools for this kind yet" (e.g. placeholder body).
  tools: ViewTools | null;

  // Sound (#1830), only where the mounted body owns a media element it
  // can silence. `muted` and `volume` (0..1) mirror that element (its
  // volumechange is the source of truth); `toggle` flips mute without
  // touching the level; `setVolume` sets a bounded level (non-finite input
  // is ignored), and a level above zero unmutes so it can be heard. Null
  // for every other body, which is how the shell knows not to offer sound
  // controls.
  mute: { muted: boolean; volume: number; toggle: () => void; setVolume: (v: number) => void } | null;

  // Captions (#1830). Null when the mounted body has no usable subtitle
  // or captions track, which is how the shell knows not to offer them.
  captions: CaptionsCapability | null;

  // Frame review (#729). Null unless the mounted body can offer it.
  frameReview: FrameReviewCapability | null;

  // Relative seeks for a `'time'` timeline whose body defines its own
  // (#1843, the audiobook). Null: TIME_STEP_SHORT_S / TIME_STEP_LONG_S.
  timeSteps: TimeSteps | null;

  // The playback speeds the body accepts, for the shell's speed choices
  // (#1843). Null: the shell's standard set.
  rateChoices: number[] | null;
}

export function defaultController(): ViewController {
  return {
    kind: 'placeholder',
    hasTimeline: false,
    addressing: 'frames',
    totalFrames: 0,
    currentFrame: 0,
    fps: 24,
    duration: 0,
    playing: false,
    rate: 1,
    spritesUrl: null,
    spritesVttUrl: null,
    loopIn: null,
    loopOut: null,
    play: noop,
    pause: noop,
    togglePlay: noop,
    seekToFrame: noop,
    stepFrames: noop,
    setRate: noop,
    formatAnchor: (n) => String(n),
    hudExtra: '',
    tools: null,
    mute: null,
    captions: null,
    frameReview: null,
    timeSteps: null,
    rateChoices: null,
  };
}

function noop() { /* default impl */ }

// ---------------------------------------------------------------------------
// Kind detection — single source of truth so PostModal / PostCard /
// AssetCard agree on what kind of asset they're looking at.
// ---------------------------------------------------------------------------

// Kept in sync with app/internal/assets/handler.go::imageExts. SVG is
// in here so it routes to ImageView (rendered natively by the
// browser via <img>) and gets a rasterized variant ladder produced by
// the backend SVG decoder (oksvg).
// "Image" kind covers anything ImageView can mount via its hires-
// variant fallback. Native browser-renderable formats (jpg/png/gif/
// webp/avif) sit alongside formats that require the backend preview
// pipeline — ImageView fetches /variants/hires which the backend
// rasterises to WEBP for every format a worker handles. The
// Download original link in Details still gives the user the
// source bytes.
//
// Routing groups:
//   raster (native)     : jpg / jpeg / png / gif / webp / bmp / avif
//   raster (heavy)      : tiff / heic / heif / hdr / exr / pic
//   vector              : svg (oksvg), eps / ps (Ghostscript)
//   authoring           : psd / psb (preview/psd.go)
//   document / ebook    : epub / mobi (preview/epub.go) — cover only
//   comic               : cbz / cbr / cb7 (preview/comic.go) — cover only
//
// For ebook + comic the hires variant is the cover page only. A
// proper multi-page reader is its own future view body; for now
// the cover + Details metadata is the same user experience the
// browse-card already provides.
const IMAGE_EXTS = new Set([
  'jpg', 'jpeg', 'png', 'gif', 'webp', 'bmp', 'tiff', 'tif',
  'avif', 'heic', 'heif', 'svg',
  'hdr', 'exr', 'pic',
  // Raw camera (Phase 1.18.A-3.B). Backend extracts the embedded
  // JPEG preview baked by the camera ISP and fans it through the
  // standard raster ladder — the viewer never sees the raw bytes
  // and never tries to demosaic in the browser.
  'cr2', 'nef', 'dng', 'arw', 'rw2',
  // Vector + Photoshop sources — backend preview workers
  // rasterise these to a WEBP hires variant.
  'eps', 'ps', 'psd', 'psb',
  // Layered work files (#1835): Krita / OpenRaster. The worker renders
  // the ladder from their saved composite; ImageView shows a contain
  // rung of it, never the original (see LAYERED_WORK_EXTS).
  'kra', 'ora',
  // Comic + MOBI — cover thumbnail only for now. ComicView
  // (page-by-page reader) is its own future view body. MOBI is
  // included optimistically — backend support lands when the
  // ebook worker grows it; until then the viewer falls back to
  // the source file + ImageView's friendly placeholder.
  'mobi',
  'cbz', 'cbr', 'cb7',
  // EPUB used to live here for cover-only display. It now lives
  // under the 'ebook' kind below + routes to EpubView, a real
  // page-by-page reader. Kept this comment as routing-history.
]);

// 'ebook' is the semantic kind for any page-by-page document.
// The view body is picked by extension inside AssetViewer:
//   epub → EpubView (the goreader-backed reader)
//   mobi → future MobiView when backend support lands
// Both share the kind so panel tools / shortcuts can live on the
// kind level without each format duplicating chrome.
const EBOOK_EXTS = new Set(['epub']);

// 'doc' is the semantic kind for any plaintext / code / structured-
// text document. Routes to DocView (CodeMirror 6 — read-only first
// cut, edit later). One kind covers every text-shaped format so the
// reading prefs, find/replace, annotations, and bookmarks live in
// one place and don't need to be wired per-extension.
//
// Kept deliberately broad — anything a text editor would open is
// fair game here. Office documents (.docx / .odt / .rtf) need a
// backend converter so they sit out for now; a future Phase D will
// route them through the doc kind via server-side text extraction.
const DOC_EXTS = new Set([
  // plain
  'txt', 'log', 'csv', 'tsv',
  // markdown / docs
  'md', 'markdown', 'mdx', 'rst', 'adoc', 'org',
  // config / data
  'json', 'jsonc', 'yaml', 'yml', 'toml', 'ini', 'cfg', 'conf',
  'env', 'properties',
  // shell / build
  'sh', 'bash', 'zsh', 'fish', 'ps1',
  'makefile', 'mk', 'dockerfile', 'gitignore', 'gitattributes',
  // programming languages
  'py', 'pyi', 'rb', 'lua', 'pl', 'pm',
  'js', 'mjs', 'cjs', 'jsx', 'ts', 'tsx',
  'go', 'rs', 'java', 'kt', 'kts', 'scala', 'swift', 'dart',
  'c', 'h', 'cpp', 'cc', 'cxx', 'hpp', 'hh', 'm', 'mm', 'cs',
  'php', 'hs', 'erl', 'ex', 'exs', 'clj', 'cljs', 'edn',
  // web (svg lives in IMAGE_EXTS — it renders natively as an
  // image. Users wanting to see svg source can flip the asset
  // type via the metadata panel; future "view as text" override
  // will surface here.)
  'html', 'htm', 'css', 'scss', 'sass', 'less',
  'vue', 'svelte',
  // data + queries
  'sql', 'graphql', 'gql', 'xml', 'plist',
  // patches / diffs
  'patch', 'diff',
]);
// Kept in sync with app/internal/assets/handler.go::videoExts. Camera-
// proxy + broadcast formats included so a GoPro .lrv / Insta360 .insv
// / AVCHD .mts / .m2ts / DVD .vob / broadcast .mxf / Flash .f4v
// upload lands as Video instead of Photo or placeholder.
const VIDEO_EXTS = new Set([
  'mp4', 'mov', 'mkv', 'webm', 'avi', 'wmv', 'mpg', 'mpeg', '3gp',
  'flv', 'm4v', 'ts', 'lrv', 'insv', 'mts', 'm2ts', 'vob', 'f4v',
  'mxf',
]);
const AUDIO_EXTS = new Set([
  'mp3', 'wav', 'flac', 'ogg', 'oga', 'm4a', 'aac', 'opus',
]);
// 'audiobook' is the semantic kind for spoken-word long-form audio.
// .m4b is the de-facto container (AAC inside MP4 with chapter atoms);
// .aax is Audible's encrypted variant — currently a placeholder since
// decryption needs activation bytes per Amazon account.
const AUDIOBOOK_EXTS = new Set(['m4b', 'aax']);
// 'archive' kind covers every container the ArchiveView can browse
// without extraction. Mirrors preview.archive.SupportedExtensions
// + the assets/handler.go archiveExtsHandler dispatcher.
// .cbz / .cbr / .cb7 stay on 'image' (comic-cover preview path);
// the archive viewer ignores them since the comic reader is a
// better fit for sequential image-page browsing.
const ARCHIVE_EXTS = new Set([
  'zip', 'jar', 'war', 'ear', 'apk', 'ipa',
  '7z', 'rar',
  'tar', 'tgz', 'tbz2', 'txz',
]);
const PDF_EXTS = new Set(['pdf']);
// Kept in sync with app/internal/preview/font.go::fontExts.
const FONT_EXTS = new Set(['ttf', 'otf', 'ttc', 'otc', 'woff', 'woff2']);
// Kept in sync with app/internal/assets/handler.go::modelExts. Anything
// the backend treats as a 3D upload should match here so the browse
// card swaps to the 3D hover-scrub (6×6 turntable sprite) instead of
// the video grid (10×10), and AssetViewer mounts ModelView instead of
// the generic placeholder.
//
// mb / ma / max stay on the frontend list as a viewer placeholder hint
// even though the backend pipeline can't render them yet.
const MODEL_EXTS = new Set([
  'glb', 'gltf', 'obj', 'fbx', 'blend', 'mview',
  'dae', 'ply', 'stl', '3ds', 'x3d', 'wrl',
  'usd', 'usda', 'usdc', 'usdz', 'abc',
  'md2', 'md3', 'mdl', 'ms3d',
  'mb', 'ma', 'max',
]);

// Layered work files with a saved composite (#1835): Krita .kra and
// OpenRaster .ora. They are `image` kind, but the original is a ZIP work
// file no <img> can open, so ImageView draws the server's contain rung
// (from the configured ladder) and never requests `/file` for them. The
// Go mirror is preview/dispatch.LayeredImageExts.
const LAYERED_WORK_EXTS = new Set(['kra', 'ora']);

/** True for a layered work file the viewer shows through its derived
 *  canvas rather than its original (#1835). Normalised like
 *  kindForExtension: case and one leading dot do not matter. */
export function isLayeredWorkExt(ext: string | null | undefined): boolean {
  if (!ext) return false;
  return LAYERED_WORK_EXTS.has(ext.toLowerCase().replace(/^\./, ''));
}

export function kindForExtension(ext: string | null | undefined): ViewKind {
  if (!ext) return 'placeholder';
  const e = ext.toLowerCase().replace(/^\./, '');
  if (EBOOK_EXTS.has(e)) return 'ebook';
  if (AUDIOBOOK_EXTS.has(e)) return 'audiobook';
  if (IMAGE_EXTS.has(e)) return 'image';
  if (VIDEO_EXTS.has(e)) return 'video';
  if (AUDIO_EXTS.has(e)) return 'audio';
  if (PDF_EXTS.has(e)) return 'pdf';
  if (FONT_EXTS.has(e)) return 'font';
  if (MODEL_EXTS.has(e)) return '3d';
  if (DOC_EXTS.has(e)) return 'doc';
  if (ARCHIVE_EXTS.has(e)) return 'archive';
  return 'placeholder';
}

// Asset-type refs that override the extension-based kind. A PNG
// uploaded as a Sprite (ref=13) routes to SpriteView even though
// `.png` would otherwise resolve to `image`. Mirror of the
// asset_types table seeded by migrations 00031 / 00033 / 00034.
const ASSET_TYPE_KIND: Record<number, ViewKind> = {
  6: 'archive',
  11: 'audiobook',
  13: 'sprite',
};

/** Resolve the view kind from an asset's full shape. Prefers
 *  asset_type when set (so a sprite atlas PNG opens in SpriteView
 *  even though its extension says image); falls back to the
 *  extension-based detector. */
export function kindForAsset(asset: { asset_type?: number | null; file_extension?: string | null }): ViewKind {
  if (asset.asset_type != null) {
    const k = ASSET_TYPE_KIND[asset.asset_type];
    if (k) return k;
  }
  return kindForExtension(asset.file_extension);
}

export function isImageExt(ext: string | null | undefined): boolean {
  return kindForExtension(ext) === 'image';
}
export function isVideoExt(ext: string | null | undefined): boolean {
  return kindForExtension(ext) === 'video';
}
export function is3DExt(ext: string | null | undefined): boolean {
  return kindForExtension(ext) === '3d';
}
export function isDocExt(ext: string | null | undefined): boolean {
  return kindForExtension(ext) === 'doc';
}
export function isAudiobookExt(ext: string | null | undefined): boolean {
  return kindForExtension(ext) === 'audiobook';
}
export function isArchiveExt(ext: string | null | undefined): boolean {
  return kindForExtension(ext) === 'archive';
}
