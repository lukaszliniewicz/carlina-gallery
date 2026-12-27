import type { Fetcher } from './api';
export type { Fetcher } from './api';

export const MAPLIBRE_VERSION = '6.4.1';
export const MAPLIBRE_WORKER_URL = '/vendor/maplibre-gl-worker-6.4.1.mjs';
export const MAX_MERCATOR_LATITUDE = 85.05112878;

export type MapRenderer = {
  id: 'open';
  engine: 'maplibre-gl-js';
  version: string;
};

export type MapProfile = {
  id: 'open-vector' | 'local-fixture';
  style_url: string;
  attribution: string;
  attribution_url?: string;
  center: [number, number];
  initial_zoom: number;
  bounds?: [number, number, number, number];
  min_zoom?: number;
  max_zoom?: number;
  vector: true;
  satellite: false;
  hybrid: false;
  external_requests: false;
};

export type MapConfig = {
  contract_version: 'places-v1';
  enabled: boolean;
  renderers: MapRenderer[];
  profile?: MapProfile;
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

export async function getMapConfig(fetcher: Fetcher = fetch): Promise<MapConfig> {
  const response = await fetchWithTimeout(fetcher, '/api/v1/maps/config', {
    headers: { Accept: 'application/json' }
  });
  const payload: unknown = await response.json();
  if (!response.ok || !isMapConfig(payload)) {
    throw new Error(`Unexpected map configuration response (${response.status})`);
  }
  return payload;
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

function isMapConfig(value: unknown): value is MapConfig {
  if (typeof value !== 'object' || value === null) return false;
  const candidate = value as Partial<MapConfig>;
  if (
    !hasExactKeys(value, ['contract_version', 'enabled', 'renderers', 'profile']) ||
    candidate.contract_version !== 'places-v1' ||
    typeof candidate.enabled !== 'boolean' ||
    !Array.isArray(candidate.renderers) ||
    candidate.renderers.length !== 1 ||
    !candidate.renderers.every(isMapRenderer)
  ) {
    return false;
  }
  return candidate.enabled ? isMapProfile(candidate.profile) : candidate.profile === undefined;
}

function isMapRenderer(value: unknown): value is MapRenderer {
  if (typeof value !== 'object' || value === null) return false;
  const candidate = value as Partial<MapRenderer>;
  return (
    hasExactKeys(value, ['id', 'engine', 'version']) &&
    candidate.id === 'open' &&
    candidate.engine === 'maplibre-gl-js' &&
    candidate.version === MAPLIBRE_VERSION
  );
}

function isMapProfile(value: unknown): value is MapProfile {
  if (typeof value !== 'object' || value === null) return false;
  const candidate = value as Partial<MapProfile>;
  if (
    !hasExactKeys(value, [
      'id',
      'style_url',
      'attribution',
      'attribution_url',
      'center',
      'initial_zoom',
      'bounds',
      'min_zoom',
      'max_zoom',
      'vector',
      'satellite',
      'hybrid',
      'external_requests'
    ])
  ) {
    return false;
  }
  return (
    (candidate.id === 'open-vector' || candidate.id === 'local-fixture') &&
    isSafeStyleURL(candidate.style_url) &&
    isPlainAttribution(candidate.attribution) &&
    (candidate.attribution_url === undefined || isSafeAttributionURL(candidate.attribution_url)) &&
    isNumberTuple(candidate.center, 2) &&
    isCameraCenter(candidate.center) &&
    isZoom(candidate.initial_zoom) &&
    (candidate.bounds === undefined || (isNumberTuple(candidate.bounds, 4) && isCameraBounds(candidate.bounds))) &&
    (candidate.min_zoom === undefined || isZoom(candidate.min_zoom)) &&
    (candidate.max_zoom === undefined || isZoom(candidate.max_zoom)) &&
    isConsistentCamera(candidate) &&
    candidate.vector === true &&
    candidate.satellite === false &&
    candidate.hybrid === false &&
    candidate.external_requests === false
  );
}

const MAX_ATTRIBUTION_LENGTH = 256;
const utf8Encoder = new TextEncoder();

function hasExactKeys(value: object, allowed: string[]): boolean {
  const allowedKeys = new Set(allowed);
  return Object.keys(value).every((key) => allowedKeys.has(key));
}

function isSafeStyleURL(value: unknown): value is string {
  if (typeof value !== 'string' || value.length < 2 || value.length > 1024 || !value.startsWith('/')) {
    return false;
  }
  if (!/^\/[A-Za-z0-9._~!$&()*+,;=:@/-]+$/.test(value) || value.includes('//')) return false;
  if (/(^|\/)\.\.?($|\/)/.test(value)) return false;
  try {
    const parsed = new URL(value, 'https://carlina.invalid');
    return parsed.origin === 'https://carlina.invalid' && parsed.pathname === value;
  } catch {
    return false;
  }
}

function isPlainAttribution(value: unknown): value is string {
  return (
    typeof value === 'string' &&
    value.trim().length > 0 &&
    value.length <= MAX_ATTRIBUTION_LENGTH &&
    [...value].length <= MAX_ATTRIBUTION_LENGTH &&
    utf8Encoder.encode(value).length <= MAX_ATTRIBUTION_LENGTH &&
    !/[<>\\"'\u0000-\u001f\u007f-\u009f]/u.test(value) &&
    !hasInvalidEnvironmentCodePoint(value)
  );
}

function isSafeAttributionURL(value: unknown): value is string {
  if (
    typeof value !== 'string' ||
    utf8Encoder.encode(value).length > 2048 ||
    /[\\"'\u0000-\u001f\u007f-\u009f]/u.test(value) ||
    hasInvalidEnvironmentCodePoint(value)
  )
    return false;
  try {
    const parsed = new URL(value);
    return parsed.protocol === 'https:' && parsed.username === '' && parsed.password === '';
  } catch {
    return false;
  }
}

function hasInvalidEnvironmentCodePoint(value: string): boolean {
  for (const character of value) {
    const codePoint = character.codePointAt(0);
    if (
      codePoint === undefined ||
      (codePoint >= 0xd800 && codePoint <= 0xdfff) ||
      codePoint === 0xfeff ||
      (codePoint >= 0xfdd0 && codePoint <= 0xfdef) ||
      (codePoint & 0xffff) === 0xfffe ||
      (codePoint & 0xffff) === 0xffff
    ) {
      return true;
    }
  }
  return false;
}

function isZoom(value: unknown): value is number {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 && value <= 22;
}

function isCameraCenter(value: [number, number]): boolean {
  return value[0] >= -180 && value[0] <= 180 && value[1] >= -MAX_MERCATOR_LATITUDE && value[1] <= MAX_MERCATOR_LATITUDE;
}

function isCameraBounds(value: [number, number, number, number]): boolean {
  return (
    value[0] >= -180 &&
    value[0] <= 180 &&
    value[1] >= -MAX_MERCATOR_LATITUDE &&
    value[1] <= MAX_MERCATOR_LATITUDE &&
    value[2] >= -180 &&
    value[2] <= 180 &&
    value[3] >= -MAX_MERCATOR_LATITUDE &&
    value[3] <= MAX_MERCATOR_LATITUDE &&
    value[0] < value[2] &&
    value[1] < value[3]
  );
}

function isConsistentCamera(candidate: Partial<MapProfile>): boolean {
  const bounds = candidate.bounds;
  if (
    bounds &&
    (candidate.center![0] < bounds[0] ||
      candidate.center![0] > bounds[2] ||
      candidate.center![1] < bounds[1] ||
      candidate.center![1] > bounds[3])
  ) {
    return false;
  }
  if (candidate.min_zoom !== undefined && candidate.max_zoom !== undefined && candidate.min_zoom > candidate.max_zoom) {
    return false;
  }
  if (candidate.min_zoom !== undefined && candidate.initial_zoom! < candidate.min_zoom) return false;
  if (candidate.max_zoom !== undefined && candidate.initial_zoom! > candidate.max_zoom) return false;
  return true;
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
