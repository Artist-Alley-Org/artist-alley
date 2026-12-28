// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// ModelSession — shared reactive state between ModelView (the
// canvas-area three.js renderer) and ModelTool (the side-panel
// toolbox). Mirrors the EbookSession / SpriteSession pattern:
// object-literal $state holding every field both sides touch, plus
// helper methods bound on directly. Both ends bind the same
// instance so flipping the environment preset in the panel updates
// the renderer without an event bus.
//
// Persistence split:
//   * Per-asset (localStorage keyed on asset id):
//       savedView   — camera bookmark the user explicitly "Saved"
//   * Per-tab (localStorage, global key):
//       reading prefs the user wants applied to EVERY model:
//       env preset, tone mapping, exposure, lighting preset, render
//       mode, grid/axes, auto-rotate, projection / FOV / up axis.
//       Material overrides DON'T persist — they're per-asset and
//       per-session (the user can re-apply or save with the asset
//       later via the "save companion" path that lands with custom
//       materials).
//
// State the VIEWER fills in (not user-controlled, not persisted):
//   materials, clips, currentClip, animationTime, stats. Side panel
//   reads these to render its surfaces but never writes them.
//
// Whenever you add a field: decide which bucket (per-asset / global
// / viewer-fill) and update read+write helpers below.

// #1255 — the shared web-storage accessor. This module used to hold a
// private `readLS`/`writeLS` pair, and four sibling sessions held
// byte-identical copies of it; one implementation now, imported by name.
import { readStoredJSON, writeStoredJSON } from '$lib/util/storage';

import type { EnvPresetId, ToneMappingId } from './environments';
import {
  DEFAULT_KEY_INTENSITY,
  DEFAULT_FILL_INTENSITY,
  DEFAULT_RIM_INTENSITY,
} from './defaultLighting';
// #1849 viewport looks: the canonical default appearance lives there, and
// the factory DEFAULTS below are built from it rather than copying it.
import {
  BUILTIN_VIEWPORTS,
  DEFAULT_VIEWPORT_LOOK,
  VIEWPORT_CUSTOM_KEY,
  VIEWPORT_SELECTION_KEY,
  VIEWPORT_STORE_VERSION,
  activeViewport,
  clampLookNumber,
  normalizeAzimuth,
  parseCustom,
  parseLook,
  parseSelection,
  snapshotLook,
  type BuiltinViewportId,
  type ViewportActive,
  type ViewportLook,
  type ViewportPresetId,
} from './viewportPresets';

export type LightingPresetId =
  | 'three-point' | 'studio' | 'outdoor' | 'showroom' | 'custom';
export type RenderModeId =
  | 'solid' | 'wireframe' | 'overlay' | 'xray' | 'normals' | 'matcap';
export type ProjectionId = 'perspective' | 'orthographic';
export type UpAxisId = 'y' | 'z';
export type CameraPresetId =
  | 'iso' | 'front' | 'back' | 'left' | 'right' | 'top' | 'bottom';

export interface SavedView {
  pos: [number, number, number];
  target: [number, number, number];
  zoom: number;
  fov: number;
}

export interface MaterialEntry {
  /** Stable id assigned by the viewer (UUID per encounter). */
  id: string;
  /** Material.name from the source file, or "(unnamed)". */
  name: string;
  /** How many meshes reference this material. */
  meshCount: number;
  /** Original PBR values, for "Reset" to restore. */
  baseColor: string;     // hex
  baseMetalness: number;
  baseRoughness: number;
}

export interface MaterialOverride {
  color?: string;
  metalness?: number;
  roughness?: number;
}

export interface ClipEntry { name: string; duration: number; }

export interface ModelStats {
  vertices: number;
  triangles: number;
  meshes: number;
  materials: number;
  textures: number;
  drawCalls: number;
  fileSize: number | null; // bytes from /file HEAD; null if unknown
}

export interface ModelSession {
  // ── Camera ───────────────────────────────────────────────────
  cameraPreset: CameraPresetId | 'custom';
  projection: ProjectionId;
  /** Perspective field-of-view (degrees). Ignored when projection
   *  is orthographic; we keep the value so toggling back restores
   *  the user's choice. */
  fov: number;
  /** User-saved camera bookmark for this asset (Persistent across
   *  re-opens via localStorage). null = nothing saved. */
  savedView: SavedView | null;
  upAxis: UpAxisId;
  autoRotate: boolean;
  autoRotateSpeed: number;

  // ── Environment ──────────────────────────────────────────────
  envPreset: EnvPresetId;
  /** Multiplier on `scene.environmentIntensity` (three r163+).
   *  Range 0–3; default 1. */
  envIntensity: number;
  /** When true the environment renders as the scene background;
   *  when false the background falls back to the panel-defined
   *  flat color so the model pops without env clutter. */
  backgroundVisible: boolean;
  toneMapping: ToneMappingId;
  exposure: number;

  // ── Lighting ─────────────────────────────────────────────────
  lightingPreset: LightingPresetId;
  keyEnabled: boolean;
  keyIntensity: number;
  /** Spherical angles for the key light, both in degrees:
   *  azimuth = 0 → +Z, 90 → +X (looking down from above);
   *  elevation = 0 → horizon, 90 → straight up. */
  keyAzimuth: number;
  keyElevation: number;
  keyColor: string;
  fillEnabled: boolean;
  fillIntensity: number;
  rimEnabled: boolean;
  rimIntensity: number;
  shadows: boolean;
  shadowSoftness: number;     // 0..1 → maps to PCF radius
  groundPlane: boolean;
  contactShadow: boolean;

  // ── Display ──────────────────────────────────────────────────
  renderMode: RenderModeId;
  showGrid: boolean;
  showAxes: boolean;
  showBoundingBox: boolean;

  // ── Materials (viewer-populated, panel-edits-via-overrides) ──
  materials: MaterialEntry[];
  /** Per-material edits keyed on MaterialEntry.id. */
  materialOverrides: Record<string, MaterialOverride>;

  // ── Animation (viewer-populated, panel-drives transport) ─────
  clips: ClipEntry[];
  /** Index into clips; -1 = none (model has no clips, or "Off"). */
  currentClip: number;
  animationPlaying: boolean;
  animationSpeed: number;
  animationLoop: boolean;
  /** Seconds into the current clip. Viewer writes on every frame
   *  during playback; panel writes when the user scrubs. */
  animationTime: number;

  // ── Stats (viewer-populated, read-only from panel) ───────────
  stats: ModelStats | null;
  /** Loading lifecycle visible to the panel so it can render a
   *  spinner / disable controls during model load. */
  loading: boolean;
  loadError: string | null;
  /** Which backend the current asset rendered through. `three` is
   *  the GLTF/FBX/OBJ pipeline that drives every panel section
   *  reactively. `marmoset` is Marmoset Toolbag's closed-source
   *  WebViewer — it only exposes resetCamera/resize, so the panel
   *  hides sections it can't drive and points the user at
   *  Marmoset's built-in in-canvas chrome instead. `null` while
   *  loading. */
  backend: 'three' | 'marmoset' | null;

  // ── Camera commands (#1845) ──────────────────────────────────
  /** Request counters for the repeatable camera moves. frameAll() and
   *  resetCamera() increment them; ModelView watches them and moves the
   *  mounted backend's camera once per request. They live on the state
   *  itself so they stay reactive (getters copied by Object.assign were
   *  read once and froze at 0). Never persisted; a new asset gets a new
   *  session, so they start again at 0. */
  frameAllRequests: number;
  resetCameraRequests: number;

  // ── Viewport looks (#1849) ───────────────────────────────────
  /** The look last chosen (a built-in or the saved Custom), or null when
   *  none has been chosen yet. Persisted. Manual edits leave it as is;
   *  currentViewport() reports whether the settings still match it. */
  viewportSelection: ViewportPresetId | null;
  /** The user's saved Custom look: a value snapshot of the supported
   *  visual settings, or null when none has been saved. Persisted. */
  customViewport: ViewportLook | null;
}

export interface ModelSessionOpts { assetId: string; }

export interface ModelSessionMethods {
  // Camera
  setCameraPreset(p: CameraPresetId): void;
  setProjection(p: ProjectionId): void;
  setFov(deg: number): void;
  setUpAxis(a: UpAxisId): void;
  saveCurrentView(view: SavedView): void;
  clearSavedView(): void;
  frameAll(): void;            // requests viewer to re-frame
  resetCamera(): void;         // requests viewer to reset to initial pose
  toggleAutoRotate(): void;
  setAutoRotateSpeed(v: number): void;

  // Environment
  setEnvPreset(p: EnvPresetId): void;
  setEnvIntensity(v: number): void;
  toggleBackgroundVisible(): void;
  setToneMapping(t: ToneMappingId): void;
  setExposure(v: number): void;

  // Lighting
  setLightingPreset(p: LightingPresetId): void;
  setKeyEnabled(v: boolean): void;
  setKeyIntensity(v: number): void;
  setKeyAzimuth(deg: number): void;
  setKeyElevation(deg: number): void;
  setKeyColor(hex: string): void;
  setFillEnabled(v: boolean): void;
  setFillIntensity(v: number): void;
  setRimEnabled(v: boolean): void;
  setRimIntensity(v: number): void;
  toggleShadows(): void;
  setShadowSoftness(v: number): void;
  toggleGroundPlane(): void;
  toggleContactShadow(): void;

  // Display
  setRenderMode(m: RenderModeId): void;
  toggleGrid(): void;
  toggleAxes(): void;
  toggleBoundingBox(): void;

  // Materials
  setMaterialOverride(id: string, patch: MaterialOverride): void;
  resetMaterialOverride(id: string): void;
  resetAllMaterials(): void;

  // Animation (panel commands)
  selectClip(idx: number): void;
  toggleAnimationPlaying(): void;
  setAnimationSpeed(v: number): void;
  toggleAnimationLoop(): void;
  /** Panel-initiated scrub. Viewer's effect on animationTime
   *  syncs the mixer when the value comes from outside. */
  scrubAnimation(seconds: number): void;

  /** Viewer-side reset on remount — called when a new asset
   *  loads to clear material/clip lists + stats. */
  resetForReload(): void;
  /** Full user-facing "reset to factory defaults". Snaps every
   *  persisted preference back to the canonical baseline (env,
   *  lighting, display, camera, materials) AND clears the
   *  per-asset saved view. Used by the panel's prominent reset
   *  button so a user who's been tinkering can get back to the
   *  out-of-the-box look without manually un-toggling each
   *  control. The viewer's $effects pick the changes up
   *  reactively. */
  resetAll(): void;

  // Viewport looks (#1849)
  /** Set every supported visual setting to a built-in look and select it. */
  applyViewportPreset(id: BuiltinViewportId): void;
  /** Save the current visual settings as Custom (a copy) and select it.
   *  False, with the previous Custom kept, when a current value is not one
   *  the viewer accepts (out of range or not finite). */
  saveCustomViewport(): boolean;
  /** Apply the saved Custom look and select it. False when none is saved. */
  restoreCustomViewport(): boolean;
  /** The look the viewer currently shows, or 'modified' after manual edits
   *  that match no look. A method, not a getter, so it stays live. */
  currentViewport(): ViewportActive;

  /** Viewer-published callbacks — populated by ModelView when the
   *  three.js scene mounts. Undefined while loading or for the
   *  marmoset path (which doesn't expose camera state). The panel
   *  checks `if (session.snapshotView)` before calling. */
  snapshotView?: () => SavedView;
  restoreSavedView?: () => void;
}

export type ModelSessionInstance =
  ModelSession & ModelSessionMethods & { assetId: string };

// localStorage scoping: per-asset keys for things that only make
// sense for one model; global keys for the "I always read in
// sepia" style display prefs the user wants applied everywhere.
const VIEW_KEY = (id: string) => `aa.model.${id}.savedView`;

const G_ENV          = 'aa.model.envPreset';
const G_ENV_INT      = 'aa.model.envIntensity';
const G_BG_VIS       = 'aa.model.backgroundVisible';
const G_TONE         = 'aa.model.toneMapping';
const G_EXPOSURE     = 'aa.model.exposure';
const G_LIGHT_PRESET = 'aa.model.lightingPreset';
const G_KEY_ENABLED  = 'aa.model.keyEnabled';
const G_KEY_INTENS   = 'aa.model.keyIntensity';
const G_KEY_AZ       = 'aa.model.keyAzimuth';
const G_KEY_EL       = 'aa.model.keyElevation';
const G_KEY_COLOR    = 'aa.model.keyColor';
const G_FILL_EN      = 'aa.model.fillEnabled';
const G_FILL_INT     = 'aa.model.fillIntensity';
const G_RIM_EN       = 'aa.model.rimEnabled';
const G_RIM_INT      = 'aa.model.rimIntensity';
const G_SHADOWS      = 'aa.model.shadows';
const G_SHADOW_SOFT  = 'aa.model.shadowSoftness';
const G_GROUND       = 'aa.model.groundPlane';
const G_CONTACT      = 'aa.model.contactShadow';
const G_RENDER_MODE  = 'aa.model.renderMode';
const G_GRID         = 'aa.model.showGrid';
const G_AXES         = 'aa.model.showAxes';
const G_BBOX         = 'aa.model.showBoundingBox';
const G_PROJECTION   = 'aa.model.projection';
const G_FOV          = 'aa.model.fov';
const G_UP_AXIS      = 'aa.model.upAxis';
const G_AUTO_ROTATE  = 'aa.model.autoRotate';
const G_AUTO_SPEED   = 'aa.model.autoRotateSpeed';
// #1849: VIEWPORT_SELECTION_KEY and VIEWPORT_CUSTOM_KEY (viewportPresets.ts).

// Factory defaults. Centralised so the createModelSession initial
// reads AND the user-facing "Reset to defaults" button agree on
// the canonical starting point. Anything tweaked through the panel
// drifts away from these values; resetAll() snaps everything back.
//
// #1849: the visual settings ARE the Artist Alley viewport look
// (DEFAULT_VIEWPORT_LOOK, whose intensities come from the shared default
// rig, #509); only the settings outside a look are added here.
const DEFAULTS = {
  ...DEFAULT_VIEWPORT_LOOK,
  upAxis: 'y' as UpAxisId,
  autoRotate: false,
  autoRotateSpeed: 2.0,
};

export function createModelSession(opts: ModelSessionOpts): ModelSessionInstance {
  const state = $state<ModelSession>({
    // Camera
    cameraPreset: 'iso',
    projection: readStoredJSON<ProjectionId>(G_PROJECTION, DEFAULTS.projection),
    fov: readStoredJSON<number>(G_FOV, DEFAULTS.fov),
    savedView: readStoredJSON<SavedView | null>(VIEW_KEY(opts.assetId), null),
    upAxis: readStoredJSON<UpAxisId>(G_UP_AXIS, DEFAULTS.upAxis),
    autoRotate: readStoredJSON<boolean>(G_AUTO_ROTATE, DEFAULTS.autoRotate),
    autoRotateSpeed: readStoredJSON<number>(G_AUTO_SPEED, DEFAULTS.autoRotateSpeed),

    // Environment
    envPreset: readStoredJSON<EnvPresetId>(G_ENV, DEFAULTS.envPreset),
    envIntensity: readStoredJSON<number>(G_ENV_INT, DEFAULTS.envIntensity),
    backgroundVisible: readStoredJSON<boolean>(G_BG_VIS, DEFAULTS.backgroundVisible),
    toneMapping: readStoredJSON<ToneMappingId>(G_TONE, DEFAULTS.toneMapping),
    exposure: readStoredJSON<number>(G_EXPOSURE, DEFAULTS.exposure),

    // Lighting
    lightingPreset: readStoredJSON<LightingPresetId>(G_LIGHT_PRESET, DEFAULTS.lightingPreset),
    keyEnabled: readStoredJSON<boolean>(G_KEY_ENABLED, DEFAULTS.keyEnabled),
    keyIntensity: readStoredJSON<number>(G_KEY_INTENS, DEFAULTS.keyIntensity),
    keyAzimuth: readStoredJSON<number>(G_KEY_AZ, DEFAULTS.keyAzimuth),
    keyElevation: readStoredJSON<number>(G_KEY_EL, DEFAULTS.keyElevation),
    keyColor: readStoredJSON<string>(G_KEY_COLOR, DEFAULTS.keyColor),
    fillEnabled: readStoredJSON<boolean>(G_FILL_EN, DEFAULTS.fillEnabled),
    fillIntensity: readStoredJSON<number>(G_FILL_INT, DEFAULTS.fillIntensity),
    rimEnabled: readStoredJSON<boolean>(G_RIM_EN, DEFAULTS.rimEnabled),
    rimIntensity: readStoredJSON<number>(G_RIM_INT, DEFAULTS.rimIntensity),
    shadows: readStoredJSON<boolean>(G_SHADOWS, DEFAULTS.shadows),
    shadowSoftness: readStoredJSON<number>(G_SHADOW_SOFT, DEFAULTS.shadowSoftness),
    groundPlane: readStoredJSON<boolean>(G_GROUND, DEFAULTS.groundPlane),
    contactShadow: readStoredJSON<boolean>(G_CONTACT, DEFAULTS.contactShadow),

    // Display
    renderMode: readStoredJSON<RenderModeId>(G_RENDER_MODE, DEFAULTS.renderMode),
    showGrid: readStoredJSON<boolean>(G_GRID, DEFAULTS.showGrid),
    showAxes: readStoredJSON<boolean>(G_AXES, DEFAULTS.showAxes),
    showBoundingBox: readStoredJSON<boolean>(G_BBOX, DEFAULTS.showBoundingBox),

    // Materials / Animation / Stats — viewer fills these in.
    materials: [],
    materialOverrides: {},
    clips: [],
    currentClip: -1,
    animationPlaying: false,
    animationSpeed: 1.0,
    animationLoop: true,
    animationTime: 0,
    stats: null,
    loading: true,
    loadError: null,
    backend: null,
    frameAllRequests: 0,
    resetCameraRequests: 0,

    // Viewport looks (#1849). Read only: nothing is written on start-up,
    // so the existing aa.model.* preferences above stay exactly as stored
    // and an absent or invalid record simply means "none".
    viewportSelection: parseSelection(readStoredJSON<unknown>(VIEWPORT_SELECTION_KEY, null)),
    customViewport: parseCustom(readStoredJSON<unknown>(VIEWPORT_CUSTOM_KEY, null)),
  });

  // ─── Camera helpers ──────────────────────────────────────────
  function setCameraPreset(p: CameraPresetId) { state.cameraPreset = p; }
  function setProjection(p: ProjectionId) {
    state.projection = p;
    writeStoredJSON(G_PROJECTION, p);
  }
  function setFov(deg: number) {
    const clamped = clampLookNumber('fov', deg);
    state.fov = clamped;
    writeStoredJSON(G_FOV, clamped);
  }
  function setUpAxis(a: UpAxisId) {
    state.upAxis = a;
    writeStoredJSON(G_UP_AXIS, a);
  }
  function saveCurrentView(view: SavedView) {
    state.savedView = view;
    writeStoredJSON(VIEW_KEY(opts.assetId), view);
  }
  function clearSavedView() {
    state.savedView = null;
    writeStoredJSON(VIEW_KEY(opts.assetId), null);
  }
  // Imperative camera moves the panel and the shared Reset view ask
  // the viewer for. Each call is one request, so repeating works.
  function frameAll() { state.frameAllRequests++; }
  function resetCamera() { state.resetCameraRequests++; }
  function toggleAutoRotate() {
    state.autoRotate = !state.autoRotate;
    writeStoredJSON(G_AUTO_ROTATE, state.autoRotate);
  }
  function setAutoRotateSpeed(v: number) {
    const clamped = Math.max(0.1, Math.min(8.0, v));
    state.autoRotateSpeed = clamped;
    writeStoredJSON(G_AUTO_SPEED, clamped);
  }

  // ─── Environment ─────────────────────────────────────────────
  function setEnvPreset(p: EnvPresetId) {
    state.envPreset = p;
    writeStoredJSON(G_ENV, p);
  }
  function setEnvIntensity(v: number) {
    const clamped = clampLookNumber('envIntensity', v);
    state.envIntensity = clamped;
    writeStoredJSON(G_ENV_INT, clamped);
  }
  function toggleBackgroundVisible() {
    state.backgroundVisible = !state.backgroundVisible;
    writeStoredJSON(G_BG_VIS, state.backgroundVisible);
  }
  function setToneMapping(t: ToneMappingId) {
    state.toneMapping = t;
    writeStoredJSON(G_TONE, t);
  }
  function setExposure(v: number) {
    const clamped = clampLookNumber('exposure', v);
    state.exposure = clamped;
    writeStoredJSON(G_EXPOSURE, clamped);
  }

  // ─── Lighting ────────────────────────────────────────────────
  function setLightingPreset(p: LightingPresetId) {
    state.lightingPreset = p;
    writeStoredJSON(G_LIGHT_PRESET, p);
    // Each preset stamps a set of toggles / intensities so the
    // user doesn't have to flip 6 controls one-by-one. Switching
    // back to 'custom' preserves their tweaks.
    if (p === 'three-point') {
      // The canonical three-point rig — the same look as the fresh
      // default, which IS 'three-point' (#509). Sourced from the shared
      // default-lighting constants so selecting the preset reproduces
      // the thumbnail-matching default and can't drift from it.
      state.keyEnabled = true;  state.keyIntensity = DEFAULT_KEY_INTENSITY;
      state.fillEnabled = true; state.fillIntensity = DEFAULT_FILL_INTENSITY;
      state.rimEnabled = true;  state.rimIntensity = DEFAULT_RIM_INTENSITY;
      state.shadows = true;
    } else if (p === 'studio') {
      state.keyEnabled = true;  state.keyIntensity = 1.4;
      state.fillEnabled = true; state.fillIntensity = 0.7;
      state.rimEnabled = false; state.rimIntensity = 0;
      state.shadows = true;
    } else if (p === 'outdoor') {
      state.keyEnabled = true;  state.keyIntensity = 2.2;
      state.fillEnabled = false; state.fillIntensity = 0;
      state.rimEnabled = false;  state.rimIntensity = 0;
      state.shadows = true;
    } else if (p === 'showroom') {
      state.keyEnabled = true;  state.keyIntensity = 1.0;
      state.fillEnabled = true; state.fillIntensity = 0.9;
      state.rimEnabled = true;  state.rimIntensity = 1.2;
      state.shadows = false;
    }
    // #1849: persist what the recipe stamped, so a reload shows the same
    // lighting. These values used to live only in memory: choosing
    // Showroom (shadows off) and reopening brought shadows back on.
    if (p !== 'custom') {
      writeStoredJSON(G_KEY_ENABLED, state.keyEnabled);
      writeStoredJSON(G_KEY_INTENS, state.keyIntensity);
      writeStoredJSON(G_FILL_EN, state.fillEnabled);
      writeStoredJSON(G_FILL_INT, state.fillIntensity);
      writeStoredJSON(G_RIM_EN, state.rimEnabled);
      writeStoredJSON(G_RIM_INT, state.rimIntensity);
      writeStoredJSON(G_SHADOWS, state.shadows);
    }
  }
  function setKeyEnabled(v: boolean) { state.keyEnabled = v; writeStoredJSON(G_KEY_ENABLED, v); }
  function setKeyIntensity(v: number) { const c = clampLookNumber('keyIntensity', v); state.keyIntensity = c; writeStoredJSON(G_KEY_INTENS, c); }
  function setKeyAzimuth(d: number) { const c = normalizeAzimuth(d); state.keyAzimuth = c; writeStoredJSON(G_KEY_AZ, c); }
  function setKeyElevation(d: number) { const c = clampLookNumber('keyElevation', d); state.keyElevation = c; writeStoredJSON(G_KEY_EL, c); }
  function setKeyColor(hex: string) { state.keyColor = hex; writeStoredJSON(G_KEY_COLOR, hex); }
  function setFillEnabled(v: boolean) { state.fillEnabled = v; writeStoredJSON(G_FILL_EN, v); }
  function setFillIntensity(v: number) { const c = clampLookNumber('fillIntensity', v); state.fillIntensity = c; writeStoredJSON(G_FILL_INT, c); }
  function setRimEnabled(v: boolean) { state.rimEnabled = v; writeStoredJSON(G_RIM_EN, v); }
  function setRimIntensity(v: number) { const c = clampLookNumber('rimIntensity', v); state.rimIntensity = c; writeStoredJSON(G_RIM_INT, c); }
  function toggleShadows() { state.shadows = !state.shadows; writeStoredJSON(G_SHADOWS, state.shadows); }
  function setShadowSoftness(v: number) { const c = clampLookNumber('shadowSoftness', v); state.shadowSoftness = c; writeStoredJSON(G_SHADOW_SOFT, c); }
  function toggleGroundPlane() { state.groundPlane = !state.groundPlane; writeStoredJSON(G_GROUND, state.groundPlane); }
  function toggleContactShadow() { state.contactShadow = !state.contactShadow; writeStoredJSON(G_CONTACT, state.contactShadow); }

  // ─── Display ─────────────────────────────────────────────────
  function setRenderMode(m: RenderModeId) {
    state.renderMode = m;
    writeStoredJSON(G_RENDER_MODE, m);
  }
  function toggleGrid() { state.showGrid = !state.showGrid; writeStoredJSON(G_GRID, state.showGrid); }
  function toggleAxes() { state.showAxes = !state.showAxes; writeStoredJSON(G_AXES, state.showAxes); }
  function toggleBoundingBox() { state.showBoundingBox = !state.showBoundingBox; writeStoredJSON(G_BBOX, state.showBoundingBox); }

  // ─── Materials ───────────────────────────────────────────────
  function setMaterialOverride(id: string, patch: MaterialOverride) {
    state.materialOverrides = {
      ...state.materialOverrides,
      [id]: { ...state.materialOverrides[id], ...patch },
    };
  }
  function resetMaterialOverride(id: string) {
    const next = { ...state.materialOverrides };
    delete next[id];
    state.materialOverrides = next;
  }
  function resetAllMaterials() {
    state.materialOverrides = {};
  }

  // ─── Animation ───────────────────────────────────────────────
  function selectClip(idx: number) {
    state.currentClip = idx;
    state.animationTime = 0;
    state.animationPlaying = idx >= 0; // auto-start on selection
  }
  function toggleAnimationPlaying() { state.animationPlaying = !state.animationPlaying; }
  function setAnimationSpeed(v: number) { state.animationSpeed = Math.max(0.1, Math.min(4, v)); }
  function toggleAnimationLoop() { state.animationLoop = !state.animationLoop; }
  function scrubAnimation(seconds: number) {
    state.animationTime = Math.max(0, seconds);
  }

  function resetForReload() {
    state.materials = [];
    state.materialOverrides = {};
    state.clips = [];
    state.currentClip = -1;
    state.animationPlaying = false;
    state.animationTime = 0;
    state.stats = null;
    state.loading = true;
    state.loadError = null;
    state.cameraPreset = 'iso';
    state.backend = null;
  }

  function resetAll() {
    // Re-stamp every persisted field from the canonical defaults.
    // Setters write through to localStorage so a fresh page load
    // sees the factory state, not the user's old picks.
    setUpAxis(DEFAULTS.upAxis);
    if (state.autoRotate !== DEFAULTS.autoRotate) toggleAutoRotate();
    setAutoRotateSpeed(DEFAULTS.autoRotateSpeed);

    // Every visual setting: the Artist Alley look (#1849), through the
    // same setters a manual edit uses (lighting preset first, then the
    // individual knobs, so tweaked elevation / azimuth / colours snap
    // back too).
    applyLook(DEFAULT_VIEWPORT_LOOK);

    resetAllMaterials();
    clearSavedView();
    // Camera position — let the viewer respond to the trigger.
    state.cameraPreset = 'iso';
    resetCamera();
    // #1849: the factory look is the Artist Alley look. A saved Custom
    // look is kept for later recall.
    selectViewport('artist-alley');
  }

  // ─── Viewport looks (#1849) ──────────────────────────────────
  function selectViewport(id: ViewportPresetId) {
    state.viewportSelection = id;
    writeStoredJSON(VIEWPORT_SELECTION_KEY, { v: VIEWPORT_STORE_VERSION, id });
  }
  /** Every supported visual setting through its own setter, so values are
   *  clamped and persisted exactly as manual edits are. The lighting
   *  preset goes first: its recipe stamps key/fill/rim/shadows, and the
   *  look's own values then win. */
  function applyLook(l: ViewportLook) {
    setProjection(l.projection);
    setFov(l.fov);
    setEnvPreset(l.envPreset);
    setEnvIntensity(l.envIntensity);
    setBool('backgroundVisible', G_BG_VIS, l.backgroundVisible);
    setToneMapping(l.toneMapping);
    setExposure(l.exposure);
    setLightingPreset(l.lightingPreset);
    setKeyEnabled(l.keyEnabled);
    setKeyIntensity(l.keyIntensity);
    setKeyAzimuth(l.keyAzimuth);
    setKeyElevation(l.keyElevation);
    setKeyColor(l.keyColor);
    setFillEnabled(l.fillEnabled);
    setFillIntensity(l.fillIntensity);
    setRimEnabled(l.rimEnabled);
    setRimIntensity(l.rimIntensity);
    setBool('shadows', G_SHADOWS, l.shadows);
    setShadowSoftness(l.shadowSoftness);
    setBool('groundPlane', G_GROUND, l.groundPlane);
    setBool('contactShadow', G_CONTACT, l.contactShadow);
    setRenderMode(l.renderMode);
    setBool('showGrid', G_GRID, l.showGrid);
    setBool('showAxes', G_AXES, l.showAxes);
    setBool('showBoundingBox', G_BBOX, l.showBoundingBox);
  }
  /** A boolean display setting set to a value and persisted, whatever it
   *  was (the toggles flip; a look must land on an exact value). */
  type BoolField = 'backgroundVisible' | 'shadows' | 'groundPlane' | 'contactShadow' | 'showGrid' | 'showAxes' | 'showBoundingBox';
  function setBool(field: BoolField, key: string, v: boolean) {
    state[field] = v;
    writeStoredJSON(key, v);
  }
  function applyViewportPreset(id: BuiltinViewportId) {
    applyLook(BUILTIN_VIEWPORTS[id].look);
    selectViewport(id);
  }
  function saveCustomViewport(): boolean {
    // The exact current values, validated the same way a stored record is;
    // an invalid live value leaves the previous saved Custom in place.
    const snap = parseLook(snapshotLook(state));
    if (!snap) return false;
    state.customViewport = snap;
    writeStoredJSON(VIEWPORT_CUSTOM_KEY, { v: VIEWPORT_STORE_VERSION, look: snap });
    selectViewport('custom');
    return true;
  }
  function restoreCustomViewport(): boolean {
    const saved = state.customViewport;
    if (!saved) return false;
    applyLook(saved);
    selectViewport('custom');
    return true;
  }
  function currentViewport(): ViewportActive {
    return activeViewport(snapshotLook(state), state.viewportSelection, state.customViewport);
  }

  return Object.assign(state as ModelSessionInstance, {
    assetId: opts.assetId,
    setCameraPreset, setProjection, setFov, setUpAxis,
    saveCurrentView, clearSavedView, frameAll, resetCamera,
    toggleAutoRotate, setAutoRotateSpeed,
    setEnvPreset, setEnvIntensity, toggleBackgroundVisible,
    setToneMapping, setExposure,
    setLightingPreset, setKeyEnabled, setKeyIntensity,
    setKeyAzimuth, setKeyElevation, setKeyColor,
    setFillEnabled, setFillIntensity, setRimEnabled, setRimIntensity,
    toggleShadows, setShadowSoftness, toggleGroundPlane, toggleContactShadow,
    setRenderMode, toggleGrid, toggleAxes, toggleBoundingBox,
    setMaterialOverride, resetMaterialOverride, resetAllMaterials,
    selectClip, toggleAnimationPlaying, setAnimationSpeed,
    toggleAnimationLoop, scrubAnimation,
    resetForReload, resetAll,
    applyViewportPreset, saveCustomViewport, restoreCustomViewport, currentViewport,
  });
}
