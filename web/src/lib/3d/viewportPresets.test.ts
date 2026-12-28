// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1849 viewport looks: the built-in recipes, and the session's look API
// (apply, save and restore Custom, report the active look) against real
// localStorage (happy-dom), including records written before #1849.

import { beforeEach, describe, expect, it } from 'vitest';
import {
  BUILTIN_VIEWPORTS,
  BUILTIN_VIEWPORT_IDS,
  DEFAULT_VIEWPORT_LOOK,
  LOOK_LIMITS,
  VIEWPORT_CUSTOM_KEY,
  VIEWPORT_FIELDS,
  VIEWPORT_SELECTION_KEY,
  looksEqual,
  parseCustom,
  parseLook,
  parseSelection,
  snapshotLook,
  type ViewportLook,
} from './viewportPresets';
import { createModelSession } from './session.svelte';

const ASSET = 'asset-1849';

/** The factory visual settings as they were before #1849 (dev 5e48ad98
 *  DEFAULTS, with the shared rig's constants written out): the default
 *  look must be exactly this. */
const PRE_1849_DEFAULTS: ViewportLook = {
  projection: 'perspective', fov: 45,
  envPreset: 'studio', envIntensity: 1.0, backgroundVisible: false,
  toneMapping: 'aces', exposure: 1.0,
  lightingPreset: 'three-point', keyEnabled: true, keyIntensity: 2.2,
  keyAzimuth: 45, keyElevation: 55, keyColor: '#ffffff',
  fillEnabled: true, fillIntensity: 0.8, rimEnabled: true, rimIntensity: 1.0,
  shadows: true, shadowSoftness: 0.5, groundPlane: false, contactShadow: true,
  renderMode: 'solid', showGrid: false, showAxes: false, showBoundingBox: false,
};

/** A prior state far from every built-in. */
function scramble(s: ReturnType<typeof createModelSession>) {
  s.setProjection('orthographic');
  s.setFov(80);
  s.setEnvPreset('night');
  s.setEnvIntensity(2.5);
  if (!s.backgroundVisible) s.toggleBackgroundVisible();
  s.setToneMapping('cineon');
  s.setExposure(2.0);
  s.setLightingPreset('showroom');
  s.setKeyEnabled(false);
  s.setKeyAzimuth(200);
  s.setKeyElevation(-10);
  s.setKeyColor('#ff0000');
  s.setRimIntensity(3);
  s.setShadowSoftness(0.9);
  if (!s.groundPlane) s.toggleGroundPlane();
  s.setRenderMode('xray');
  if (!s.showAxes) s.toggleAxes();
  if (!s.showBoundingBox) s.toggleBoundingBox();
}

beforeEach(() => localStorage.clear());

describe('built-in viewport recipes', () => {
  it('are complete, distinct from one another, and cite versioned sources', () => {
    for (const id of BUILTIN_VIEWPORT_IDS) {
      const v = BUILTIN_VIEWPORTS[id];
      expect(v.id).toBe(id);
      expect(Object.keys(v.look).sort()).toEqual([...VIEWPORT_FIELDS].sort());
      expect(parseLook(v.look), `${id} is not a valid look`).not.toBeNull();
      for (const f of Object.keys(v.documented)) expect(VIEWPORT_FIELDS).toContain(f);
      for (const url of v.sources) expect(url).toMatch(/\/(6000\.0|2026)\//);
    }
    for (const a of BUILTIN_VIEWPORT_IDS)
      for (const b of BUILTIN_VIEWPORT_IDS)
        if (a !== b) expect(looksEqual(BUILTIN_VIEWPORTS[a].look, BUILTIN_VIEWPORTS[b].look), `${a} equals ${b}`).toBe(false);
  });

  it('pin the three camera references as three.js vertical FOVs, and never carry an up axis', () => {
    const deg = (r: number) => (r * 180) / Math.PI;
    // Unity 6000.0 SceneView default perspective FOV, vertical.
    expect(BUILTIN_VIEWPORTS.unity.look.fov).toBe(60);
    // Maya camera node: 35 mm focal length, 24 mm aperture height.
    expect(BUILTIN_VIEWPORTS.maya.look.fov).toBe(Math.round(deg(2 * Math.atan(24 / (2 * 35)))));
    expect(BUILTIN_VIEWPORTS.maya.look.fov).toBe(38);
    // 3ds Max: 45 degrees horizontal, vertical at an assumed 16:9.
    expect(BUILTIN_VIEWPORTS['3dsmax'].look.fov).toBe(Math.round(deg(2 * Math.atan(Math.tan(Math.PI / 8) / (16 / 9)))));
    expect(BUILTIN_VIEWPORTS['3dsmax'].look.fov).toBe(26);
    expect(BUILTIN_VIEWPORTS['3dsmax'].documented.fov).toMatch(/45\.0 degrees/);
    // Artist Alley keeps its factory 45 vertical.
    expect(BUILTIN_VIEWPORTS['artist-alley'].look.fov).toBe(45);
    for (const id of BUILTIN_VIEWPORT_IDS) expect('upAxis' in BUILTIN_VIEWPORTS[id].look).toBe(false);
  });

  it('the Artist Alley look is the unchanged factory appearance', () => {
    expect(snapshotLook(DEFAULT_VIEWPORT_LOOK)).toEqual(PRE_1849_DEFAULTS);
    expect(BUILTIN_VIEWPORTS['artist-alley'].look).toBe(DEFAULT_VIEWPORT_LOOK);
  });
});

describe('session viewport looks', () => {
  it('a fresh session shows the default look and writes nothing on start-up', () => {
    const s = createModelSession({ assetId: ASSET });
    expect(snapshotLook(s)).toEqual(PRE_1849_DEFAULTS);
    expect(s.viewportSelection).toBeNull();
    expect(s.customViewport).toBeNull();
    expect(s.currentViewport()).toBe('artist-alley');
    expect(localStorage.length).toBe(0);
  });

  it('keeps legacy aa.model.* preferences exactly as stored and reports them as modified', () => {
    localStorage.setItem('aa.model.fov', JSON.stringify(60));
    localStorage.setItem('aa.model.envPreset', JSON.stringify('night'));
    localStorage.setItem('aa.model.showGrid', JSON.stringify(true));
    localStorage.setItem('aa.model.upAxis', JSON.stringify('z'));
    const before = JSON.stringify(Object.entries(localStorage).sort());
    const s = createModelSession({ assetId: ASSET });
    expect(s.fov).toBe(60);
    expect(s.envPreset).toBe('night');
    expect(s.showGrid).toBe(true);
    expect(s.upAxis).toBe('z');
    expect(s.currentViewport()).toBe('modified');
    expect(JSON.stringify(Object.entries(localStorage).sort())).toBe(before);
    expect(localStorage.getItem(VIEWPORT_SELECTION_KEY)).toBeNull();
  });

  it('applies each built-in deterministically from any prior state, repeatedly', () => {
    for (const id of BUILTIN_VIEWPORT_IDS) {
      const s = createModelSession({ assetId: ASSET });
      scramble(s);
      s.applyViewportPreset(id);
      expect(looksEqual(snapshotLook(s), BUILTIN_VIEWPORTS[id].look), `${id} after scramble`).toBe(true);
      expect(s.currentViewport()).toBe(id);
      s.applyViewportPreset(id);
      expect(looksEqual(snapshotLook(s), BUILTIN_VIEWPORTS[id].look), `${id} applied twice`).toBe(true);
      expect(JSON.parse(localStorage.getItem(VIEWPORT_SELECTION_KEY)!)).toEqual({ v: 1, id });
      // Persisted like manual edits: a reopened session shows the same look.
      const reopened = createModelSession({ assetId: ASSET });
      expect(reopened.currentViewport()).toBe(id);
    }
  });

  it('a lighting preset is persisted with the values it stamps (a reload shows the same lighting)', () => {
    const s = createModelSession({ assetId: ASSET });
    s.setLightingPreset('showroom');
    const reopened = createModelSession({ assetId: ASSET });
    expect(reopened.lightingPreset).toBe('showroom');
    expect(reopened.shadows).toBe(false);
    expect(reopened.rimIntensity).toBe(1.2);
    expect(reopened.fillIntensity).toBe(0.9);
  });

  it('reports a manual edit as modified, keeps the selection, and re-applying restores the look', () => {
    const s = createModelSession({ assetId: ASSET });
    s.applyViewportPreset('maya');
    s.setFov(70);
    expect(s.currentViewport()).toBe('modified');
    expect(s.viewportSelection).toBe('maya');
    const reopened = createModelSession({ assetId: ASSET });
    expect(reopened.fov).toBe(70);
    expect(reopened.currentViewport()).toBe('modified');
    s.applyViewportPreset('maya');
    expect(s.currentViewport()).toBe('maya');
  });

  it('saves Custom as a value snapshot that later edits and built-ins do not overwrite', () => {
    const s = createModelSession({ assetId: ASSET });
    s.applyViewportPreset('unity');
    s.setFov(30);
    s.setKeyColor('#123456');
    s.saveCustomViewport();
    const saved = snapshotLook(s);
    expect(s.customViewport).toEqual(saved);
    expect(s.currentViewport()).toBe('custom');

    s.setFov(88);
    s.applyViewportPreset('3dsmax');
    expect(s.customViewport).toEqual(saved);
    expect(s.customViewport!.fov).toBe(30);
    expect(s.currentViewport()).toBe('3dsmax');

    // Reload: the saved Custom and the last selection come back.
    const reopened = createModelSession({ assetId: ASSET });
    expect(reopened.customViewport).toEqual(saved);
    expect(reopened.viewportSelection).toBe('3dsmax');
    expect(reopened.restoreCustomViewport()).toBe(true);
    expect(snapshotLook(reopened)).toEqual(saved);
    expect(reopened.currentViewport()).toBe('custom');
    // Restoring does not alias the saved record to the live settings.
    reopened.setFov(50);
    expect(reopened.customViewport!.fov).toBe(30);
  });

  it('ignores absent or invalid stored records', () => {
    for (const bad of ['not json', JSON.stringify({ v: 2, id: 'maya' }), JSON.stringify({ v: 1, id: 'blender' }), JSON.stringify('maya')]) {
      localStorage.clear();
      localStorage.setItem(VIEWPORT_SELECTION_KEY, bad);
      expect(createModelSession({ assetId: ASSET }).viewportSelection).toBeNull();
    }
    const valid = snapshotLook(BUILTIN_VIEWPORTS.maya.look);
    for (const look of [{ ...valid, fov: 'wide' }, { ...valid, envPreset: 'moon' }, { ...valid, keyColor: 'red' }, (({ showGrid: _, ...rest }) => rest)(valid)]) {
      localStorage.clear();
      localStorage.setItem(VIEWPORT_CUSTOM_KEY, JSON.stringify({ v: 1, look }));
      const s = createModelSession({ assetId: ASSET });
      expect(s.customViewport).toBeNull();
      expect(s.restoreCustomViewport()).toBe(false);
    }
    expect(parseSelection(null)).toBeNull();
    expect(parseCustom({ v: 1, look: valid })).toEqual(valid);
    expect(parseCustom({ v: 2, look: valid })).toBeNull();
  });

  it('rejects a stored Custom the viewer cannot show exactly (out of range, not whole degrees)', () => {
    const valid = snapshotLook(BUILTIN_VIEWPORTS.unity.look);
    const bad: Array<Partial<ViewportLook>> = [
      { fov: 120 }, { fov: 14 }, { fov: 45.5 }, { exposure: 40 }, { exposure: 0 },
      { envIntensity: 3.5 }, { keyIntensity: -1 }, { keyAzimuth: 360 }, { keyAzimuth: -5 },
      { keyElevation: 91 }, { fillIntensity: 5 }, { rimIntensity: 9 }, { shadowSoftness: 1.5 },
    ];
    for (const patch of bad) {
      localStorage.clear();
      localStorage.setItem(VIEWPORT_CUSTOM_KEY, JSON.stringify({ v: 1, look: { ...valid, ...patch } }));
      const s = createModelSession({ assetId: ASSET });
      expect(s.customViewport, JSON.stringify(patch)).toBeNull();
      expect(s.restoreCustomViewport(), JSON.stringify(patch)).toBe(false);
    }
  });

  it('restores every accepted Custom to an exact match (no silent clamping)', () => {
    for (const id of BUILTIN_VIEWPORT_IDS) {
      localStorage.clear();
      const look = snapshotLook(BUILTIN_VIEWPORTS[id].look);
      localStorage.setItem(VIEWPORT_CUSTOM_KEY, JSON.stringify({ v: 1, look }));
      const s = createModelSession({ assetId: ASSET });
      expect(s.customViewport).toEqual(look);
      scramble(s);
      expect(s.restoreCustomViewport()).toBe(true);
      expect(snapshotLook(s)).toEqual(look);
      expect(s.currentViewport()).toBe('custom');
    }
  });

  it('never treats a non-finite value as matching, and will not save one as Custom', () => {
    const nan = { ...snapshotLook(DEFAULT_VIEWPORT_LOOK), fov: Number.NaN };
    expect(looksEqual(nan, nan)).toBe(false);

    const s = createModelSession({ assetId: ASSET });
    s.applyViewportPreset('maya');
    expect(s.saveCustomViewport()).toBe(true);
    const saved = snapshotLook(s);
    s.fov = Number.NaN;
    expect(s.currentViewport()).toBe('modified');
    expect(s.saveCustomViewport()).toBe(false);
    expect(s.customViewport).toEqual(saved);
    expect(JSON.parse(localStorage.getItem(VIEWPORT_CUSTOM_KEY)!).look).toEqual(saved);

    // A legacy record that is not a number (JSON stores NaN as null).
    localStorage.clear();
    localStorage.setItem('aa.model.fov', 'null');
    const legacy = createModelSession({ assetId: ASSET });
    expect(legacy.currentViewport()).toBe('modified');
    expect(legacy.saveCustomViewport()).toBe(false);
    expect(legacy.customViewport).toBeNull();
  });

  it('saves valid legacy values exactly, and the setters clamp to the same shared limits', () => {
    localStorage.setItem('aa.model.fov', JSON.stringify(72));
    localStorage.setItem('aa.model.exposure', JSON.stringify(1.35));
    const s = createModelSession({ assetId: ASSET });
    expect(s.saveCustomViewport()).toBe(true);
    expect(s.customViewport!.fov).toBe(72);
    expect(s.customViewport!.exposure).toBe(1.35);

    s.setFov(200); expect(s.fov).toBe(LOOK_LIMITS.fov.max);
    s.setFov(1); expect(s.fov).toBe(LOOK_LIMITS.fov.min);
    s.setExposure(40); expect(s.exposure).toBe(LOOK_LIMITS.exposure.max);
    s.setEnvIntensity(-2); expect(s.envIntensity).toBe(LOOK_LIMITS.envIntensity.min);
    s.setKeyIntensity(99); expect(s.keyIntensity).toBe(LOOK_LIMITS.keyIntensity.max);
    s.setKeyElevation(120); expect(s.keyElevation).toBe(LOOK_LIMITS.keyElevation.max);
    s.setFillIntensity(9); expect(s.fillIntensity).toBe(LOOK_LIMITS.fillIntensity.max);
    s.setRimIntensity(9); expect(s.rimIntensity).toBe(LOOK_LIMITS.rimIntensity.max);
    s.setShadowSoftness(3); expect(s.shadowSoftness).toBe(LOOK_LIMITS.shadowSoftness.max);
    s.setKeyAzimuth(400); expect(s.keyAzimuth).toBe(40);
  });

  it('leaves per-asset, transient and camera-command state alone', () => {
    const s = createModelSession({ assetId: ASSET });
    const view = { pos: [1, 2, 3] as [number, number, number], target: [0, 0, 0] as [number, number, number], zoom: 1, fov: 45 };
    s.saveCurrentView(view);
    s.setUpAxis('z');
    s.setMaterialOverride('m1', { color: '#00ff00' });
    s.clips = [{ name: 'Spin', duration: 1 }];
    s.selectClip(0);
    s.scrubAnimation(0.4);
    s.setCameraPreset('front');
    const frame = s.frameAllRequests, reset = s.resetCameraRequests;

    s.applyViewportPreset('3dsmax');
    s.saveCustomViewport();
    s.restoreCustomViewport();

    expect(s.savedView).toEqual(view);
    expect(s.upAxis).toBe('z');
    expect(s.materialOverrides).toEqual({ m1: { color: '#00ff00' } });
    expect(s.currentClip).toBe(0);
    expect(s.animationTime).toBe(0.4);
    expect(s.cameraPreset).toBe('front');
    expect(s.frameAllRequests).toBe(frame);
    expect(s.resetCameraRequests).toBe(reset);
  });

  it('Reset to defaults returns the default look and keeps a saved Custom for later recall', () => {
    const s = createModelSession({ assetId: ASSET });
    s.applyViewportPreset('unity');
    s.setExposure(1.7);
    s.saveCustomViewport();
    const saved = snapshotLook(s);
    s.resetAll();
    expect(snapshotLook(s)).toEqual(PRE_1849_DEFAULTS);
    expect(s.currentViewport()).toBe('artist-alley');
    expect(s.viewportSelection).toBe('artist-alley');
    expect(s.customViewport).toEqual(saved);
    expect(s.restoreCustomViewport()).toBe(true);
    expect(snapshotLook(s)).toEqual(saved);
  });
});
