import { normalizeAlbumID, normalizeCatalogFilter, normalizeCatalogSelector, type CatalogFilter } from './catalog-query';
import { MAX_MERCATOR_LATITUDE } from './maps';

const PHOTO_FEATURE_ID = /^photo:[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}:[1-9][0-9]*$/;
const CLUSTER_FEATURE_ID = /^cluster:[0-9a-f]{32}$/;

export type PlacesWorkspaceCamera = {
  center: [number, number];
  zoom: number;
  selectedFeatureID?: string;
};

/** The in-memory workspace to restore after an explicitly opened Places result. */
export type PlacesWorkspaceSnapshot = {
  filter: CatalogFilter;
  albumID: string | null;
  camera: PlacesWorkspaceCamera;
};

export type PlacesWorkspaceController = {
  /** Capture one normalized pre-result workspace; invalid state is discarded. */
  capture(filter: CatalogFilter, albumID: string | null, camera: PlacesWorkspaceCamera): boolean;
  /** Consume the snapshot exactly once, if one exists. */
  consume(): PlacesWorkspaceSnapshot | null;
  /** Drop a snapshot on sign-out, unrelated navigation, or URL adoption. */
  clear(): void;
};

/**
 * Keep Places return context in the current app instance only. It is never
 * encoded into the opaque result URL or sent to the result endpoint.
 */
export function createPlacesWorkspaceController(): PlacesWorkspaceController {
  let snapshot: PlacesWorkspaceSnapshot | null = null;

  return {
    capture(filter, albumID, camera) {
      const normalized = normalizeCatalogFilter(filter);
      const normalizedAlbumID = albumID === null ? undefined : normalizeAlbumID(albumID);
      const normalizedCamera = normalizePlacesWorkspaceCamera(camera);
      if (
        'error' in normalized ||
        (albumID !== null && !normalizedAlbumID) ||
        'error' in normalizeCatalogSelector('error' in normalized ? {} : normalized.filter, normalizedAlbumID) ||
        !normalizedCamera
      ) {
        snapshot = null;
        return false;
      }
      snapshot = {
        filter: cloneCatalogFilter(normalized.filter),
        albumID: normalizedAlbumID ?? null,
        camera: clonePlacesWorkspaceCamera(normalizedCamera)
      };
      return true;
    },
    consume() {
      const current = snapshot;
      snapshot = null;
      return current
        ? {
          filter: cloneCatalogFilter(current.filter),
          albumID: current.albumID,
          camera: clonePlacesWorkspaceCamera(current.camera)
        }
        : null;
    },
    clear() {
      snapshot = null;
    }
  };
}

export function normalizePlacesWorkspaceCamera(value: unknown): PlacesWorkspaceCamera | null {
  if (!isRecord(value) || !hasExactKeys(value, ['center', 'zoom'], ['selectedFeatureID'])) return null;
  if (
    !Array.isArray(value.center) ||
    value.center.length !== 2 ||
    !value.center.every(Number.isFinite) ||
    value.center[1] < -MAX_MERCATOR_LATITUDE ||
    value.center[1] > MAX_MERCATOR_LATITUDE ||
    typeof value.zoom !== 'number' ||
    !Number.isFinite(value.zoom) ||
    value.zoom < 0 ||
    value.zoom > 22
  ) return null;
  if (value.selectedFeatureID !== undefined && !isPlacesWorkspaceFeatureID(value.selectedFeatureID)) return null;
  return {
    center: [wrapPlacesWorkspaceLongitude(value.center[0]), value.center[1]],
    zoom: value.zoom,
    ...(value.selectedFeatureID ? { selectedFeatureID: value.selectedFeatureID } : {})
  };
}

function wrapPlacesWorkspaceLongitude(value: number): number {
  const wrapped = ((((value + 180) % 360) + 360) % 360) - 180;
  return Object.is(wrapped, -0) ? 0 : wrapped;
}

function isPlacesWorkspaceFeatureID(value: unknown): value is string {
  return typeof value === 'string' &&
    value.length <= 1024 &&
    value.trim() === value &&
    !/[\u0000-\u001f\u007f-\u009f]/u.test(value) &&
    (PHOTO_FEATURE_ID.test(value) || CLUSTER_FEATURE_ID.test(value));
}

function clonePlacesWorkspaceCamera(camera: PlacesWorkspaceCamera): PlacesWorkspaceCamera {
  return {
    center: [camera.center[0], camera.center[1]],
    zoom: camera.zoom,
    ...(camera.selectedFeatureID ? { selectedFeatureID: camera.selectedFeatureID } : {})
  };
}

function hasExactKeys(value: object, required: string[], optional: string[] = []): boolean {
  const allowed = new Set([...required, ...optional]);
  return required.every((key) => key in value) && Object.keys(value).every((key) => allowed.has(key));
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function cloneCatalogFilter(filter: CatalogFilter): CatalogFilter {
  return {
    ...filter,
    ...(filter.tagIDs ? { tagIDs: [...filter.tagIDs] } : {}),
    ...(filter.tagBranchIDs ? { tagBranchIDs: [...filter.tagBranchIDs] } : {}),
    ...(filter.analysisTagIDs ? { analysisTagIDs: [...filter.analysisTagIDs] } : {}),
    ...(filter.analysisTagBranchIDs ? { analysisTagBranchIDs: [...filter.analysisTagBranchIDs] } : {}),
    ...(filter.expression
      ? {
        expression: {
          version: 1,
          root: {
            anyOf: filter.expression.root.anyOf.map((clause) => ({
              ...clause,
              ...(clause.filenameTerms ? { filenameTerms: [...clause.filenameTerms] } : {}),
              ...(clause.tagIDs ? { tagIDs: [...clause.tagIDs] } : {}),
              ...(clause.tagBranchIDs ? { tagBranchIDs: [...clause.tagBranchIDs] } : {})
            }))
          }
        }
      }
      : {})
  };
}
