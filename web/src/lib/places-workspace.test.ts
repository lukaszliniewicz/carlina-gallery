import { describe, expect, it } from 'vitest';

import { normalizeCatalogSelector, serializeCatalogURLState } from './catalog-query';
import { createPlacesWorkspaceController, type PlacesWorkspaceCamera } from './places-workspace';

const albumID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const resultID = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
const selectedFeatureID = 'photo:cccccccc-cccc-4ccc-8ccc-cccccccccccc:7';
const camera: PlacesWorkspaceCamera = {
  center: [19.5, 50.1],
  zoom: 12.5,
  selectedFeatureID
};

describe('Places return workspace', () => {
  it('restores a filtered static-album workspace once without serializing it', () => {
    const workspace = createPlacesWorkspaceController();
    const capturedCamera = { ...camera, center: [...camera.center] as [number, number] };
    expect(workspace.capture({ q: 'mountain lake', sort: 'filename_ascending' }, albumID, capturedCamera)).toBe(true);
    capturedCamera.center[0] = 90;

    const restored = workspace.consume();
    expect(restored).toEqual({
      filter: { q: 'mountain lake', sort: 'filename_ascending' },
      albumID,
      camera
    });
    const selector = normalizeCatalogSelector(restored?.filter, restored?.albumID);
    expect('error' in selector ? selector : selector.selector).toMatchObject({
      version: 7,
      scalar: { album_id: albumID },
      sort: 'filename_ascending'
    });
    expect(workspace.consume()).toBeNull();

    expect(serializeCatalogURLState({
      view: 'timeline',
      filter: restored?.filter ?? {},
      placeResultID: resultID
    })).toBe(`?place=${resultID}`);

    workspace.capture({ q: 'forest lake' }, albumID, camera);
    workspace.clear();
    expect(workspace.consume()).toBeNull();
  });

  it('does not retain an impossible Boolean-expression plus album workspace', () => {
    expect(createPlacesWorkspaceController().capture({
      expression: {
        version: 1,
        root: { anyOf: [{ filenameTerms: ['forest'] }, { filenameTerms: ['lake'] }] }
      }
    }, albumID, camera)).toBe(false);
  });

  it('rejects malformed or out-of-range camera state and clears any prior snapshot', () => {
    const workspace = createPlacesWorkspaceController();
    expect(workspace.capture({ q: 'mountain' }, null, camera)).toBe(true);

    for (const invalid of [
      { center: [Number.NaN, 50.1], zoom: 12 },
      { center: [19.5, 50.1], zoom: -1 },
      { center: [19.5, 50.1], zoom: 23 },
      { center: [19.5, 90], zoom: 12 },
      { center: [19.5, 50.1], zoom: 12, selectedFeatureID: 'asset:private' },
      { center: [19.5, 50.1], zoom: 12, extra: true }
    ]) {
      expect(workspace.capture({ q: 'invalid' }, null, invalid as unknown as PlacesWorkspaceCamera)).toBe(false);
      expect(workspace.consume()).toBeNull();
    }
  });

  it('returns cloned camera and filter values from its one-shot heap snapshot', () => {
    const workspace = createPlacesWorkspaceController();
    const filter = { q: 'mountain', tagIDs: ['cccccccc-cccc-4ccc-8ccc-cccccccccccc'] };
    expect(workspace.capture(filter, null, camera)).toBe(true);
    filter.tagIDs[0] = 'changed-before-consume';

    const restored = workspace.consume();
    expect(restored).toEqual({
      filter: { q: 'mountain', tagIDs: ['cccccccc-cccc-4ccc-8ccc-cccccccccccc'] },
      albumID: null,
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
    expect(workspace.capture({ q: 'dateline' }, null, {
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
    expect(workspace.capture({ q: 'family' }, albumID, camera)).toBe(true);

    // Account, administration, and runtime settings all invoke this same
    // unrelated-navigation policy before changing the root view.
    workspace.clear();

    expect(workspace.consume()).toBeNull();
  });
});
