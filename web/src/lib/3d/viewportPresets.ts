// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Viewport looks (#1849): built-in presets that make the 3D viewer read
// like the tools artists check their work in (Unity, Maya, 3ds Max),
// beside Artist Alley's own default and one look the user saves.
//
// A look is a complete value for every SUPPORTED visual setting of the
// existing three.js viewer (see VIEWPORT_FIELDS), so applying one is
// deterministic from any prior state. A look deliberately leaves out:
//   * up axis: ModelView applies it by rotating the displayed mesh, so it
//     describes the FILE, not the viewer. A GLB exported Y-up must not
//     turn sideways because a 3ds Max look was chosen.
//   * auto-rotate, the per-asset saved view, material overrides and
//     animation: behaviour or per-asset state, not appearance.
//   * navigation: the viewer has one orbit scheme; DCC mouse mappings are
//     a later #1849 slice.
//
// SOURCES. "Documented" means a versioned vendor source states the value;
// everything else is an Artist Alley approximation chosen to read like the
// tool in this renderer. Vendor defaults also vary with user preferences.
// Camera FOV is stored as three.js uses it: a VERTICAL angle, with the
// aspect left responsive. The three reference values:
//   Unity 6000.0: SceneView's default perspective FOV is 60 (UnityCsReference
//     6000.0, Editor/Mono/SceneView/SceneView.cs), and the Scene Camera manual
//     describes FOV as the height of the view angle. (The source's own field
//     comment notes the stored angle can be horizontal or vertical depending
//     on aspect; we follow the manual and use 60 vertical.)
//     https://raw.githubusercontent.com/Unity-Technologies/UnityCsReference/6000.0/Editor/Mono/SceneView/SceneView.cs
//     https://docs.unity.com/en-us/engine/6000.0/manual/unity-editor/editor-windows-views-reference/using-the-scene-view/scene-view-camera
//   Maya 2026: the camera node defaults to a 35 mm focal length and a 2.4 cm
//     camera aperture height, a vertical reference framing of
//     2 * atan(24 / (2 * 35)) = 37.85, rounded to 38. A camera-node reference
//     approximation: the real viewport crop varies with film fit and aspect.
//     https://help.autodesk.com/cloudhelp/2026/ENU/Maya-Tech-Docs/Nodes/camera.html
//   3ds Max 2026: the Perspective viewport FOV defaults to 45 degrees and is
//     "the width of your view", i.e. horizontal. Converted to vertical at an
//     ASSUMED 16:9 aspect: 2 * atan(tan(22.5 deg) / (16 / 9)) = 26.23, rounded
//     to 26.
//     https://help.autodesk.com/view/3DSMAX/2026/ENU/?guid=GUID-9AD2FCC5-0DB0-4F5F-A4A1-59C0ED4F7A01
//     https://help.autodesk.com/view/3DSMAX/2026/ENU/?guid=GUID-BFED400B-685A-47D1-A52C-33213FFAE356
// Other cited facts: Unity's Shaded draw mode and skybox option
// (https://docs.unity.com/en-us/engine/6000.0/manual/working-with-scenes/scenes-manage-gameobjects/overlays/view-modes),
// Maya's perspective three-quarter default view and scene-view Default
// Lighting (https://help.autodesk.com/view/MAYAUL/2026/ENU/?guid=GUID-C1861E55-85FA-47F9-B4D2-71366875E56D,
// https://help.autodesk.com/view/MAYAUL/2026/ENU/?guid=GUID-1B8B8CF2-66F9-4262-B057-74EF1C08EDDB),
// and 3ds Max's two default lights
// (https://help.autodesk.com/cloudhelp/2026/ENU/3DSMax-Basics/files/GUID-E7FB1028-2566-4B32-801A-30079978ECDF.htm).

import type { EnvPresetId, ToneMappingId } from './environments';
import {
  DEFAULT_KEY_INTENSITY,
  DEFAULT_FILL_INTENSITY,
  DEFAULT_RIM_INTENSITY,
  DEFAULT_TONE_MAPPING,
  DEFAULT_EXPOSURE,
} from './defaultLighting';
import type { LightingPresetId, ProjectionId, RenderModeId } from './session.svelte';

/** Every visual setting a look sets, in apply order. */
export interface ViewportLook {
  projection: ProjectionId;
  fov: number;
  envPreset: EnvPresetId;
  envIntensity: number;
  backgroundVisible: boolean;
  toneMapping: ToneMappingId;
  exposure: number;
  lightingPreset: LightingPresetId;
  keyEnabled: boolean;
  keyIntensity: number;
  keyAzimuth: number;
  keyElevation: number;
  keyColor: string;
  fillEnabled: boolean;
  fillIntensity: number;
  rimEnabled: boolean;
  rimIntensity: number;
  shadows: boolean;
  shadowSoftness: number;
  groundPlane: boolean;
  contactShadow: boolean;
  renderMode: RenderModeId;
  showGrid: boolean;
  showAxes: boolean;
  showBoundingBox: boolean;
}

export const VIEWPORT_FIELDS = [
  'projection', 'fov',
  'envPreset', 'envIntensity', 'backgroundVisible', 'toneMapping', 'exposure',
  'lightingPreset', 'keyEnabled', 'keyIntensity', 'keyAzimuth', 'keyElevation', 'keyColor',
  'fillEnabled', 'fillIntensity', 'rimEnabled', 'rimIntensity',
  'shadows', 'shadowSoftness', 'groundPlane', 'contactShadow',
  'renderMode', 'showGrid', 'showAxes', 'showBoundingBox',
] as const satisfies readonly (keyof ViewportLook)[];

/** The numeric ranges the session setters enforce. One table: the setters
 *  clamp through clampLookNumber, and parseLook accepts a stored number
 *  only when clamping would leave it unchanged, so any accepted look
 *  restores to exactly itself. */
export const LOOK_LIMITS = {
  fov:            { min: 15,  max: 90, integer: true },
  envIntensity:   { min: 0,   max: 3 },
  exposure:       { min: 0.1, max: 3 },
  keyIntensity:   { min: 0,   max: 8 },
  keyElevation:   { min: -90, max: 90 },
  fillIntensity:  { min: 0,   max: 4 },
  rimIntensity:   { min: 0,   max: 4 },
  shadowSoftness: { min: 0,   max: 1 },
} as const satisfies Record<string, { min: number; max: number; integer?: boolean }>;
export type LimitedField = keyof typeof LOOK_LIMITS;

/** The value a setter stores for `v` (rounded first where the field is
 *  whole degrees). Non-finite input passes through unchanged, as before. */
export function clampLookNumber(field: LimitedField, v: number): number {
  const lim: { min: number; max: number; integer?: boolean } = LOOK_LIMITS[field];
  const x = lim.integer ? Math.round(v) : v;
  return Math.max(lim.min, Math.min(lim.max, x));
}

/** Key azimuth in degrees, wrapped into [0, 360). */
export function normalizeAzimuth(d: number): number {
  return ((d % 360) + 360) % 360;
}

export type BuiltinViewportId = 'artist-alley' | 'unity' | 'maya' | '3dsmax';
export type ViewportPresetId = BuiltinViewportId | 'custom';
/** What the viewer currently shows: a preset, or settings edited away
 *  from every preset and not saved. */
export type ViewportActive = ViewportPresetId | 'modified';

export const BUILTIN_VIEWPORT_IDS: readonly BuiltinViewportId[] = ['artist-alley', 'unity', 'maya', '3dsmax'];

/** Artist Alley's own look, and the canonical factory appearance: the
 *  session's defaults are built from this object, so the default look
 *  and the "Reset to defaults" state cannot drift apart. Intensities come
 *  from the shared default rig so a freshly opened model reads like its
 *  browse-grid thumbnail (#509). */
export const DEFAULT_VIEWPORT_LOOK: Readonly<ViewportLook> = Object.freeze({
  projection: 'perspective',
  fov: 45,
  envPreset: 'studio',
  envIntensity: 1.0,
  backgroundVisible: false,
  toneMapping: DEFAULT_TONE_MAPPING as ToneMappingId,
  exposure: DEFAULT_EXPOSURE,
  lightingPreset: 'three-point',
  keyEnabled: true,
  keyIntensity: DEFAULT_KEY_INTENSITY,
  keyAzimuth: 45,
  keyElevation: 55,
  keyColor: '#ffffff',
  fillEnabled: true,
  fillIntensity: DEFAULT_FILL_INTENSITY,
  rimEnabled: true,
  rimIntensity: DEFAULT_RIM_INTENSITY,
  shadows: true,
  shadowSoftness: 0.5,
  groundPlane: false,
  contactShadow: true,
  renderMode: 'solid',
  showGrid: false,
  showAxes: false,
  showBoundingBox: false,
});

/** A built-in look and where each of its choices comes from. */
export interface BuiltinViewport {
  id: BuiltinViewportId;
  look: Readonly<ViewportLook>;
  /** Fields whose value a cited, versioned page states. Everything not
   *  listed is an Artist Alley approximation. */
  documented: Partial<Record<keyof ViewportLook, string>>;
  sources: readonly string[];
}

const look = (overrides: Partial<ViewportLook>): Readonly<ViewportLook> =>
  Object.freeze({ ...DEFAULT_VIEWPORT_LOOK, ...overrides });

const UNITY_SOURCES = [
  'https://raw.githubusercontent.com/Unity-Technologies/UnityCsReference/6000.0/Editor/Mono/SceneView/SceneView.cs',
  'https://docs.unity.com/en-us/engine/6000.0/manual/unity-editor/editor-windows-views-reference/using-the-scene-view/scene-view-camera',
  'https://docs.unity.com/en-us/engine/6000.0/manual/working-with-scenes/scenes-manage-gameobjects/overlays/view-modes',
] as const;
const MAYA_SOURCES = [
  'https://help.autodesk.com/cloudhelp/2026/ENU/Maya-Tech-Docs/Nodes/camera.html',
  'https://help.autodesk.com/view/MAYAUL/2026/ENU/?guid=GUID-C1861E55-85FA-47F9-B4D2-71366875E56D',
  'https://help.autodesk.com/view/MAYAUL/2026/ENU/?guid=GUID-1B8B8CF2-66F9-4262-B057-74EF1C08EDDB',
] as const;
const MAX_SOURCES = [
  'https://help.autodesk.com/view/3DSMAX/2026/ENU/?guid=GUID-9AD2FCC5-0DB0-4F5F-A4A1-59C0ED4F7A01',
  'https://help.autodesk.com/cloudhelp/2026/ENU/3DSMax-Basics/files/GUID-E7FB1028-2566-4B32-801A-30079978ECDF.htm',
  'https://help.autodesk.com/view/3DSMAX/2026/ENU/?guid=GUID-BFED400B-685A-47D1-A52C-33213FFAE356',
] as const;

export const BUILTIN_VIEWPORTS: Readonly<Record<BuiltinViewportId, BuiltinViewport>> = Object.freeze({
  'artist-alley': {
    id: 'artist-alley',
    look: DEFAULT_VIEWPORT_LOOK,
    documented: {},
    sources: [],
  },
  // Unity 6 Scene view: 60 vertical FOV (documented reference, see header).
  // Approximations: the skybox as a visible outdoor environment, one
  // sun-like key light, no fill or rim, the grid shown.
  unity: {
    id: 'unity',
    look: look({
      fov: 60,
      envPreset: 'park',
      backgroundVisible: true,
      lightingPreset: 'outdoor',
      keyIntensity: 2.2, fillEnabled: false, fillIntensity: 0, rimEnabled: false, rimIntensity: 0,
      shadows: true,
      contactShadow: false,
      renderMode: 'solid',
      showGrid: true,
    }),
    documented: {
      fov: 'SceneView default perspective FOV 60 (UnityCsReference 6000.0); the manual describes FOV as the view height (vertical).',
      renderMode: 'Shaded is a documented draw mode.',
    },
    sources: UNITY_SOURCES,
  },
  // Maya 2026 Perspective view: 38 vertical FOV (camera-node reference
  // approximation, see header). Approximations: Default Lighting as one soft
  // key with no fill, rim or shadows on a flat neutral background, neutral
  // tone mapping, the grid shown. Two-sided lighting (on by default) has no
  // equivalent setting in this viewer.
  maya: {
    id: 'maya',
    look: look({
      fov: 38,
      envPreset: 'studio',
      envIntensity: 0.6,
      backgroundVisible: false,
      toneMapping: 'neutral',
      lightingPreset: 'custom',
      keyIntensity: 1.6, fillEnabled: false, fillIntensity: 0, rimEnabled: false, rimIntensity: 0,
      shadows: false,
      contactShadow: false,
      showGrid: true,
    }),
    documented: {
      fov: 'Camera node: 35 mm focal length, 2.4 cm aperture height; 2*atan(24/70) = 37.85, rounded to 38 (reference approximation).',
      projection: 'The default camera view is the Perspective view, a standard three-quarter view.',
    },
    sources: MAYA_SOURCES,
  },
  // 3ds Max 2026 Perspective viewport: 45 horizontal, 26 vertical at an
  // assumed 16:9 (see header). Approximations: the documented two default
  // lights as key and fill with no rim and no shadows, a flat background,
  // the grid shown.
  '3dsmax': {
    id: '3dsmax',
    look: look({
      fov: 26,
      envPreset: 'city',
      envIntensity: 0.8,
      backgroundVisible: false,
      toneMapping: 'linear',
      lightingPreset: 'custom',
      keyIntensity: 1.8, fillEnabled: true, fillIntensity: 1.0, rimEnabled: false, rimIntensity: 0,
      shadows: false,
      contactShadow: false,
      showGrid: true,
    }),
    documented: {
      fov: 'Perspective FOV Default=45.0 degrees, "the width of your view" (horizontal); 26 vertical at an assumed 16:9.',
      fillEnabled: 'Illuminate: "Default Lights (The default.)", "2 Lights (The default.)" (approximated as key plus fill).',
    },
    sources: MAX_SOURCES,
  },
});

/** A copy of the supported visual settings of any object that has them
 *  (a session, or a look): a value snapshot, never a reference. */
export function snapshotLook(src: ViewportLook): ViewportLook {
  const out = {} as Record<keyof ViewportLook, unknown>;
  for (const f of VIEWPORT_FIELDS) out[f] = src[f];
  return out as unknown as ViewportLook;
}

/** True when every supported visual setting matches. Numbers compare
 *  with a small tolerance so a value that went through a setter's clamp
 *  or storage still matches its look. */
export function looksEqual(a: ViewportLook, b: ViewportLook): boolean {
  for (const f of VIEWPORT_FIELDS) {
    const x = a[f], y = b[f];
    if (typeof x === 'number' && typeof y === 'number') {
      // A non-finite value never matches anything (NaN is not "equal").
      if (!Number.isFinite(x) || !Number.isFinite(y) || Math.abs(x - y) > 1e-6) return false;
    } else if (x !== y) return false;
  }
  return true;
}

const ENV_IDS: readonly EnvPresetId[] = ['studio', 'park', 'sunset', 'city', 'night', 'none'];
const TONE_IDS: readonly ToneMappingId[] = ['none', 'linear', 'reinhard', 'cineon', 'aces', 'neutral'];
const LIGHT_IDS: readonly LightingPresetId[] = ['three-point', 'studio', 'outdoor', 'showroom', 'custom'];
const RENDER_IDS: readonly RenderModeId[] = ['solid', 'wireframe', 'overlay', 'xray', 'normals', 'matcap'];
const PROJ_IDS: readonly ProjectionId[] = ['perspective', 'orthographic'];

/** A stored look, or null when it is absent or anything in it is not a
 *  value the viewer accepts. */
export function parseLook(raw: unknown): ViewportLook | null {
  if (!raw || typeof raw !== 'object') return null;
  const r = raw as Record<string, unknown>;
  const num = (k: string) => typeof r[k] === 'number' && Number.isFinite(r[k] as number);
  // A number the setter would change (out of range, or not whole degrees
  // for fov) is not a value the viewer can show, so the look is rejected.
  const lim = (k: LimitedField) => num(k) && clampLookNumber(k, r[k] as number) === r[k];
  const az = () => num('keyAzimuth') && normalizeAzimuth(r.keyAzimuth as number) === r.keyAzimuth;
  const bool = (k: string) => typeof r[k] === 'boolean';
  const oneOf = <T,>(k: string, ids: readonly T[]) => ids.includes(r[k] as T);
  const ok =
    oneOf('projection', PROJ_IDS) && lim('fov') &&
    oneOf('envPreset', ENV_IDS) && lim('envIntensity') && bool('backgroundVisible') &&
    oneOf('toneMapping', TONE_IDS) && lim('exposure') &&
    oneOf('lightingPreset', LIGHT_IDS) && bool('keyEnabled') && lim('keyIntensity') &&
    az() && lim('keyElevation') &&
    typeof r.keyColor === 'string' && /^#[0-9a-fA-F]{6}$/.test(r.keyColor) &&
    bool('fillEnabled') && lim('fillIntensity') && bool('rimEnabled') && lim('rimIntensity') &&
    bool('shadows') && lim('shadowSoftness') && bool('groundPlane') && bool('contactShadow') &&
    oneOf('renderMode', RENDER_IDS) && bool('showGrid') && bool('showAxes') && bool('showBoundingBox');
  return ok ? snapshotLook(r as unknown as ViewportLook) : null;
}

/** Stored records. Each carries a version so a later shape can be told
 *  apart and ignored rather than misread. */
export const VIEWPORT_STORE_VERSION = 1;
export const VIEWPORT_SELECTION_KEY = 'aa.model.viewport.selection';
export const VIEWPORT_CUSTOM_KEY = 'aa.model.viewport.custom';

export interface StoredSelection { v: 1; id: ViewportPresetId }
export interface StoredCustom { v: 1; look: ViewportLook }

export function parseSelection(raw: unknown): ViewportPresetId | null {
  if (!raw || typeof raw !== 'object') return null;
  const r = raw as Record<string, unknown>;
  if (r.v !== VIEWPORT_STORE_VERSION) return null;
  const id = r.id;
  return id === 'custom' || BUILTIN_VIEWPORT_IDS.includes(id as BuiltinViewportId) ? (id as ViewportPresetId) : null;
}

export function parseCustom(raw: unknown): ViewportLook | null {
  if (!raw || typeof raw !== 'object') return null;
  const r = raw as Record<string, unknown>;
  if (r.v !== VIEWPORT_STORE_VERSION) return null;
  return parseLook(r.look);
}

/** What the current settings are: the selected preset when they still
 *  match it, else whichever preset they match, else 'modified'. */
export function activeViewport(
  current: ViewportLook,
  selection: ViewportPresetId | null,
  custom: ViewportLook | null,
): ViewportActive {
  const lookOf = (id: ViewportPresetId): ViewportLook | null =>
    id === 'custom' ? custom : BUILTIN_VIEWPORTS[id].look;
  if (selection) {
    const l = lookOf(selection);
    if (l && looksEqual(current, l)) return selection;
  }
  for (const id of BUILTIN_VIEWPORT_IDS) if (looksEqual(current, BUILTIN_VIEWPORTS[id].look)) return id;
  if (custom && looksEqual(current, custom)) return 'custom';
  return 'modified';
}
