import { describe, expect, it } from 'vitest';

import { serializeCatalogURLState } from './catalog-query';
import { createPlacesWorkspaceController, type PlacesWorkspaceCamera } from './places-workspace';

const resultID = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
const selectedFeatureID = 'photo:cccccccc-cccc-4ccc-8ccc-cccccccccccc:7';
const camera: PlacesWorkspaceCamera = {
  center: [19.5, 50.1],
  zoom: 12.5,
  selectedFeatureID
};

describe('Places return workspace', () => {
  it('restores a filtered workspace once without serializing it', () => {
    const workspace = createPlacesWorkspaceController();
    const capturedCamera = { ...camera, center: [...camera.center] as [number, number] };
    expect(workspace.capture({ q: 'mountain lake', sort: 'filename_ascending' }, capturedCamera)).toBe(true);
    capturedCamera.center[0] = 90;

    const restored = workspace.consume();
    expect(restored).toEqual({
      filter: { q: 'mountain lake', sort: 'filename_ascending' },
      camera
    });
    expect(workspace.consume()).toBeNull();

    expect(serializeCatalogURLState({
      view: 'timeline',
      filter: restored?.filter ?? {},
      placeResultID: resultID
    })).toBe(`?place=${resultID}`);

    workspace.capture({ q: 'forest lake' }, camera);
    workspace.clear();
    expect(workspace.consume()).toBeNull();
  });

  it('rejects malformed or out-of-range camera state and clears any prior snapshot', () => {
    const workspace = createPlacesWorkspaceController();
    expect(workspace.capture({ q: 'mountain' }, camera)).toBe(true);

    for (const invalid of [
      { center: [Number.NaN, 50.1], zoom: 12 },
      { center: [19.5, 50.1], zoom: -1 },
      { center: [19.5, 50.1], zoom: 23 },
      { center: [19.5, 90], zoom: 12 },
      { center: [19.5, 50.1], zoom: 12, selectedFeatureID: 'asset:private' },
      { center: [19.5, 50.1], zoom: 12, extra: true }
    ]) {
      expect(workspace.capture({ q: 'invalid' }, invalid as unknown as PlacesWorkspaceCamera)).toBe(false);
      expect(workspace.consume()).toBeNull();
    }
  });

  it('returns cloned camera and filter values from its one-shot heap snapshot', () => {
    const workspace = createPlacesWorkspaceController();
    const filter = { q: 'mountain', tagIDs: ['cccccccc-cccc-4ccc-8ccc-cccccccccccc'] };
    expect(workspace.capture(filter, camera)).toBe(true);
    filter.tagIDs[0] = 'changed-before-consume';

    const restored = workspace.consume();
    expect(restored).toEqual({
      filter: { q: 'mountain', tagIDs: ['cccccccc-cccc-4ccc-8ccc-cccccccccccc'] },
      camera
    });
    if (restored) {
      restored.filter.tagIDs![0] = 'changed-after-consume';
      restored.camera.center[0] = 0;
    }
    expect(workspace.consume()).toBeNull();
  });

  it('canonicalizes MapLibre world-copy longitudes before retaining the camera', () => {
    const workspace = createPlacesWorkspaceController();
    expect(workspace.capture({ q: 'dateline' }, {
      center: [379.5, 50.1],
      zoom: 12,
      selectedFeatureID
    })).toBe(true);
    expect(workspace.consume()?.camera).toEqual({
      center: [19.5, 50.1],
      zoom: 12,
      selectedFeatureID
    });
  });

  it('drops a captured result workspace across unrelated private navigation', () => {
    const workspace = createPlacesWorkspaceController();
    expect(workspace.capture({ q: 'family' }, camera)).toBe(true);

    // Account, administration, and runtime settings all invoke this same
    // unrelated-navigation policy before changing the root view.
    workspace.clear();

    expect(workspace.consume()).toBeNull();
  });
});
