import type { Fetcher } from './api';
import { APIError } from './auth';
export type { Fetcher } from './api';

export const MAPLIBRE_WORKER_URL = '/vendor/maplibre-gl-worker-6.4.1.mjs';
export const MAX_MERCATOR_LATITUDE = 85.05112878;

/** A free map of the whole world that needs no account. */
export const OPEN_FREE_MAP_STYLE = 'https://tiles.openfreemap.org/styles/liberty';

export type MapChoice = {
  /** The address of a MapLibre style. It is empty when there is no map. */
  style_url: string;
};

export type MapFeature = {
  type: 'Feature';
  id: string;
  geometry: { type: 'Point'; coordinates: [number, number] };
  properties: {
    kind: 'photo' | 'cluster';
    count: number;
    precision: 'exact' | 'coarse';
    asset_id?: string;
    revision_id?: string;
    captured_at?: string;
    width?: number;
    height?: number;
  };
};

export type MapViewport = {
  type: 'FeatureCollection';
  contract_version: 'places-v1';
  zoom: number;
  bounds: [number, number, number, number];
  features: MapFeature[];
  truncated: boolean;
};

export type RawMapBounds = {
  west: number;
  south: number;
  east: number;
  north: number;
};

export async function getMap(fetcher: Fetcher = fetch): Promise<MapChoice> {
  return mapChoice(await fetchWithTimeout(fetcher, '/api/v1/maps/config', { headers: { Accept: 'application/json' } }));
}

export async function saveMap(styleURL: string, csrfToken: string, fetcher: Fetcher = fetch): Promise<MapChoice> {
  return mapChoice(await fetchWithTimeout(fetcher, '/api/v1/admin/settings/map', {
    method: 'PUT',
    headers: { Accept: 'application/json', 'Content-Type': 'application/json', 'X-CSRF-Token': csrfToken },
    body: JSON.stringify({ style_url: styleURL })
  }));
}

async function mapChoice(response: Response): Promise<MapChoice> {
  const payload: unknown = await response.json().catch(() => undefined);
  if (!response.ok) {
    const { code, message } = (payload as { error?: { code?: string; message?: string } } | undefined)?.error ?? {};
    throw new APIError(message ?? 'The request failed.', response.status, code ?? 'request_failed');
  }
  if (typeof payload !== 'object' || payload === null || typeof (payload as MapChoice).style_url !== 'string') {
    throw new Error('The gallery returned an invalid map setting.');
  }
  return payload as MapChoice;
}

// A style can also work a font out, for example with ['get', 'font'].
const expressions = ['get', 'var', 'concat', 'string', 'to-string', 'upcase', 'downcase', 'coalesce', 'global-state', 'config'];

/** The labels on photo markers need a font that the map's own server offers. */
export function mapFont(layers: { layout?: object }[]): string[] {
  const fonts = layers
    .map(({ layout }): unknown => (layout as Record<string, unknown> | undefined)?.['text-font'])
    .filter((font): font is string[] =>
      Array.isArray(font) && font.every((name) => typeof name === 'string') && font.length > 0 && !expressions.includes(font[0]));
  return fonts.find(([name]) => !name.includes('Italic')) ?? fonts[0] ?? ['Open Sans Regular', 'Arial Unicode MS Regular'];
}

// The server puts photos into one group that are at most this far apart on the screen.
const GROUP_PIXELS = 60;
const TILE_PIXELS = 256;

/**
 * An area that contains all photos behind the features. A group only says where
 * its middle is, so its photos can be up to the size of a group away from there.
 */
function photoArea(features: MapFeature[], zoom: number): RawMapBounds | null {
  if (!features.length) return null;
  const group = (360 / 2 ** zoom) * (GROUP_PIXELS / TILE_PIXELS);
  const area = { west: 180, south: MAX_MERCATOR_LATITUDE, east: -180, north: -MAX_MERCATOR_LATITUDE };
  for (const { geometry: { coordinates: [longitude, latitude] }, properties } of features) {
    const margin = properties.kind === 'cluster' ? group : 0;
    area.west = Math.min(area.west, longitude - margin);
    area.south = Math.min(area.south, latitude - margin);
    area.east = Math.max(area.east, longitude + margin);
    area.north = Math.max(area.north, latitude + margin);
  }
  return {
    west: Math.max(area.west, -180), south: Math.max(area.south, -MAX_MERCATOR_LATITUDE),
    east: Math.min(area.east, 180), north: Math.min(area.north, MAX_MERCATOR_LATITUDE)
  };
}

/** The part of the world where the photos are, or null if there are none. */
export async function findPhotoArea(filterToken: string, fetcher: Fetcher = fetch, signal?: AbortSignal): Promise<RawMapBounds | null> {
  let area: RawMapBounds | null = null;
  // The second look has smaller groups and therefore tells more exactly.
  for (const zoom of [3, 8]) {
    const world = { west: -180, south: -85, east: 180, north: 85 };
    const { features, truncated } = await getMapViewport(filterToken, area ?? world, zoom, fetcher, signal);
    if (truncated) break;
    area = photoArea(features, zoom);
    if (!area) break;
  }
  return area;
}

export async function getMapViewport(
  filterToken: string,
  bounds: RawMapBounds,
  zoom: number,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<MapViewport> {
  const token = filterToken.trim();
  if (token.length < 1 || token.length > 2048) {
    throw new Error('An authenticated map filter is required');
  }
  const normalized = normalizeMapBounds(bounds);
  const parameters = new URLSearchParams({
    bbox: [normalized.west, normalized.south, normalized.east, normalized.north].join(','),
    zoom: String(Math.max(0, Math.min(22, Math.floor(zoom))))
  });
  const response = await fetchWithTimeout(fetcher, `/api/v1/maps/viewport?${parameters}`, {
    headers: {
      Accept: 'application/json',
      'X-Carlina-Map-Filter': token
    }
  }, signal);
  const payload: unknown = await response.json();
  if (!response.ok || !isMapViewport(payload)) {
    throw new Error(`Unexpected map viewport response (${response.status})`);
  }
  return payload;
}

export function normalizeMapBounds(bounds: RawMapBounds): RawMapBounds {
  const values = [bounds.west, bounds.south, bounds.east, bounds.north];
  if (!values.every(Number.isFinite)) throw new Error('Map bounds must be finite');

  if (bounds.east - bounds.west >= 360) {
    return {
      west: -180,
      south: clamp(bounds.south, -MAX_MERCATOR_LATITUDE, MAX_MERCATOR_LATITUDE),
      east: 180,
      north: clamp(bounds.north, -MAX_MERCATOR_LATITUDE, MAX_MERCATOR_LATITUDE)
    };
  }
  let west = wrapLongitude(bounds.west);
  let east = wrapLongitude(bounds.east);
  if (west === east) {
    west = -180;
    east = 180;
  }
  const south = clamp(bounds.south, -MAX_MERCATOR_LATITUDE, MAX_MERCATOR_LATITUDE);
  const north = clamp(bounds.north, -MAX_MERCATOR_LATITUDE, MAX_MERCATOR_LATITUDE);
  if (south >= north) throw new Error('Map latitude bounds are invalid');
  return { west, south, east, north };
}

async function fetchWithTimeout(fetcher: Fetcher, input: RequestInfo | URL, init: RequestInit, signal?: AbortSignal): Promise<Response> {
  const controller = new AbortController();
  const abort = () => controller.abort();
  signal?.addEventListener('abort', abort, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = globalThis.setTimeout(() => controller.abort(), 8_000);
  try {
    return await fetcher(input, { ...init, signal: controller.signal });
  } finally {
    globalThis.clearTimeout(timeout);
    signal?.removeEventListener('abort', abort);
  }
}

function wrapLongitude(value: number): number {
  const wrapped = ((((value + 180) % 360) + 360) % 360) - 180;
  return Object.is(wrapped, -0) ? 0 : wrapped;
}

function clamp(value: number, minimum: number, maximum: number): number {
  return Math.min(maximum, Math.max(minimum, value));
}

function isMapViewport(value: unknown): value is MapViewport {
  if (typeof value !== 'object' || value === null) return false;
  const candidate = value as Partial<MapViewport>;
  return (
    candidate.type === 'FeatureCollection' &&
    candidate.contract_version === 'places-v1' &&
    typeof candidate.zoom === 'number' &&
    isNumberTuple(candidate.bounds, 4) &&
    Array.isArray(candidate.features) &&
    candidate.features.every(isMapFeature) &&
    typeof candidate.truncated === 'boolean'
  );
}

function isMapFeature(value: unknown): value is MapFeature {
  if (typeof value !== 'object' || value === null) return false;
  const candidate = value as Partial<MapFeature>;
  const properties = candidate.properties as Partial<MapFeature['properties']> | undefined;
  return (
    candidate.type === 'Feature' &&
    typeof candidate.id === 'string' &&
    candidate.geometry?.type === 'Point' &&
    isNumberTuple(candidate.geometry.coordinates, 2) &&
    typeof properties === 'object' &&
    properties !== null &&
    (properties.kind === 'photo' || properties.kind === 'cluster') &&
    typeof properties.count === 'number' &&
    (properties.precision === 'exact' || properties.precision === 'coarse')
  );
}

function isNumberTuple(value: unknown, length: number): value is number[] {
  return Array.isArray(value) && value.length === length && value.every(Number.isFinite);
}
