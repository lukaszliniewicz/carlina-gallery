import type { Fetcher } from './api';
import { isTimelineItem, type TimelineItem } from './gallery';
import { normalizeMapBounds, type RawMapBounds } from './maps';

/** The map-side rail is deliberately no larger than the existing Review rail. */
export const MAX_PLACES_FILMSTRIP_ITEMS = 64;
export const PLACES_FILMSTRIP_CONTRACT_VERSION = 'places-filmstrip-v1';
const PHOTO_FEATURE_ID = /^photo:[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}:[1-9][0-9]*$/;
const CLUSTER_FEATURE_ID = /^cluster:[0-9a-f]{32}$/;

export type PlacesFilmstripPointsRequest = {
  kind: 'points';
  bbox: [number, number, number, number];
  zoom: number;
  feature_ids: string[];
};

export type PlacesFilmstripClusterRequest = {
  kind: 'cluster';
  bbox: [number, number, number, number];
  zoom: number;
  feature_id: string;
};

export type PlacesFilmstripRequest = PlacesFilmstripPointsRequest | PlacesFilmstripClusterRequest;

export type PlacesFilmstripItem = {
  feature_id: string;
  item: TimelineItem;
};

export type PlacesFilmstripResponse = {
  contract_version: typeof PLACES_FILMSTRIP_CONTRACT_VERSION;
  kind: PlacesFilmstripRequest['kind'];
  feature_id?: string;
  released_count: number;
  truncated: boolean;
  items: PlacesFilmstripItem[];
};

/**
 * Keep a point request within the shared rail cap while retaining the point
 * the user actually activated when it falls beyond the viewport's first 64.
 */
export function boundPlacesFilmstripPointIDs(featureIDs: readonly string[], selectedFeatureID: string): string[] {
  const selected = normalizePointFeatureID(selectedFeatureID);
  if (!selected) throw new Error('A current point feature is required');
  const normalized: string[] = [];
  const seen = new Set<string>();
  for (const value of featureIDs) {
    const featureID = normalizePointFeatureID(value);
    if (!featureID || seen.has(featureID)) throw new Error('Places filmstrip point identities are invalid');
    normalized.push(featureID);
    seen.add(featureID);
  }
  if (!seen.has(selected)) throw new Error('The selected point is not in the current viewport');
  const bounded = normalized.slice(0, MAX_PLACES_FILMSTRIP_ITEMS);
  if (!bounded.includes(selected)) bounded[bounded.length - 1] = selected;
  return bounded;
}

export function createPlacesFilmstripRequest(
  kind: 'points',
  bounds: RawMapBounds,
  zoom: number,
  featureIDs: readonly string[]
): PlacesFilmstripPointsRequest;
export function createPlacesFilmstripRequest(
  kind: 'cluster',
  bounds: RawMapBounds,
  zoom: number,
  featureID: string
): PlacesFilmstripClusterRequest;
export function createPlacesFilmstripRequest(
  kind: PlacesFilmstripRequest['kind'],
  bounds: RawMapBounds,
  zoom: number,
  features: readonly string[] | string
): PlacesFilmstripRequest {
  const normalizedBounds = normalizeMapBounds(bounds);
  const normalizedZoom = normalizeMapZoom(zoom);
  if (kind === 'cluster') {
    const featureID = normalizeClusterFeatureID(features);
    if (!featureID) throw new Error('A current cluster feature is required');
    return {
      kind,
      bbox: [normalizedBounds.west, normalizedBounds.south, normalizedBounds.east, normalizedBounds.north],
      zoom: normalizedZoom,
      feature_id: featureID
    };
  }

  if (!Array.isArray(features) || features.length === 0 || features.length > MAX_PLACES_FILMSTRIP_ITEMS) {
    throw new Error(`Places filmstrip accepts at most ${MAX_PLACES_FILMSTRIP_ITEMS} points`);
  }
  const featureIDs: string[] = [];
  for (const feature of features) {
    const featureID = normalizePointFeatureID(feature);
    if (!featureID) throw new Error('Places filmstrip point identities are invalid');
    featureIDs.push(featureID);
  }
  const uniqueFeatureIDs = new Set(featureIDs);
  if (uniqueFeatureIDs.size !== featureIDs.length) {
    throw new Error('Places filmstrip point identities must be unique');
  }
  return {
    kind,
    bbox: [normalizedBounds.west, normalizedBounds.south, normalizedBounds.east, normalizedBounds.north],
    zoom: normalizedZoom,
    feature_ids: featureIDs
  };
}

export async function getPlacesFilmstrip(
  filterToken: string,
  request: PlacesFilmstripRequest,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<PlacesFilmstripResponse> {
  const token = filterToken.trim();
  if (!token || token.length > 2048) throw new Error('An authenticated map filter is required');
  const controller = withTimeout(signal, 8_000);
  try {
    const response = await fetcher('/api/v1/maps/filmstrip', {
      method: 'POST',
      headers: {
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-Carlina-Map-Filter': token
      },
      credentials: 'same-origin',
      cache: 'no-store',
      body: JSON.stringify(request),
      signal: controller.signal
    });
    const payload: unknown = await readJSON(response);
    if (!response.ok || !isPlacesFilmstripResponse(payload)) {
      throw new Error(`Unexpected Places filmstrip response (${response.status})`);
    }
    return payload;
  } finally {
    controller.dispose();
  }
}

export function isPlacesFilmstripResponse(value: unknown): value is PlacesFilmstripResponse {
  if (!isRecord(value) || !hasExactKeys(value, ['contract_version', 'kind', 'released_count', 'truncated', 'items'], ['feature_id'])) {
    return false;
  }
  if (
    value.contract_version !== PLACES_FILMSTRIP_CONTRACT_VERSION ||
    (value.kind !== 'points' && value.kind !== 'cluster') ||
    !isNonnegativeSafeInteger(value.released_count) ||
    typeof value.truncated !== 'boolean' ||
    !Array.isArray(value.items) ||
    value.items.length === 0 ||
    value.items.length > MAX_PLACES_FILMSTRIP_ITEMS
  ) {
    return false;
  }
  if (value.kind === 'cluster') {
    if (
      !normalizeClusterFeatureID(value.feature_id) ||
      value.released_count < 2 ||
      value.released_count < value.items.length ||
      value.truncated !== (value.released_count > value.items.length)
    ) return false;
  } else if (
    value.feature_id !== undefined ||
    value.truncated ||
    value.released_count !== value.items.length
  ) return false;

  const seen = new Set<string>();
  return value.items.every((entry) => {
    if (!isRecord(entry) || !hasExactKeys(entry, ['feature_id', 'item']) || !isTimelineItem(entry.item)) {
      return false;
    }
    const featureID = normalizePointFeatureID(entry.feature_id);
    if (!featureID || seen.has(featureID)) return false;
    seen.add(featureID);
    return true;
  });
}

function normalizeMapZoom(value: number): number {
  if (!Number.isFinite(value)) throw new Error('Map zoom must be finite');
  return Math.max(0, Math.min(22, Math.floor(value)));
}

function normalizePointFeatureID(value: unknown): string | undefined {
  return isSafeFeatureID(value) && PHOTO_FEATURE_ID.test(value) ? value : undefined;
}

function normalizeClusterFeatureID(value: unknown): string | undefined {
  return isSafeFeatureID(value) && CLUSTER_FEATURE_ID.test(value) ? value : undefined;
}

function isSafeFeatureID(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 1024 && value.trim() === value && !/[\u0000-\u001f\u007f-\u009f]/u.test(value);
}

function isNonnegativeSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function hasExactKeys(value: unknown, required: string[], optional: string[] = []): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const allowed = new Set([...required, ...optional]);
  return required.every((key) => key in value) && Object.keys(value).every((key) => allowed.has(key));
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function withTimeout(signal: AbortSignal | undefined, timeoutMS: number) {
  const controller = new AbortController();
  const abort = () => controller.abort();
  signal?.addEventListener('abort', abort, { once: true });
  if (signal?.aborted) controller.abort();
  const timer = globalThis.setTimeout(() => controller.abort(), timeoutMS);
  return {
    signal: controller.signal,
    dispose: () => {
      globalThis.clearTimeout(timer);
      signal?.removeEventListener('abort', abort);
    }
  };
}

async function readJSON(response: Response): Promise<unknown> {
  try {
    return await response.json();
  } catch {
    return null;
  }
}
