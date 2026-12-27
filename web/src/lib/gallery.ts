import { APIError } from './auth';
import type { Previews } from './previews.svelte';
import { encodeCatalogExpression, isCatalogSort, normalizeAlbumID, normalizeCatalogFilter, type CatalogExpression, type CatalogSort } from './catalog-query';

export type CaptureProvenance =
  | 'exif_offset'
  | 'exif_local_unresolved'
  | 'legacy_resolved'
  | 'exif_timezone_resolved'
  | 'filename_timezone_resolved'
  | 'source_modified'
  | 'exif_timezone_ambiguous'
  | 'exif_timezone_nonexistent'
  | 'filename_local_unresolved'
  | 'user_correction';

export type TimelineItem = {
  asset_id: string;
  revision_id: string;
  library_id: string;
  library_name: string;
  filename: string;
  width: number;
  height: number;
  captured_at?: string;
  // A camera wall timestamp is metadata, never an implicit UTC instant.
  captured_local?: string;
  capture_provenance?: CaptureProvenance;
  capture_timezone?: string;
  capture_precision?: 'day' | 'second';
  capture_offset_minutes?: number;
  created_at: string;
  date_basis: 'capture' | 'import_fallback' | 'import';
  previews: Previews;
};

export type TimelinePage = {
  items: TimelineItem[];
  next_cursor?: string;
  /** Present only for an opaque Places result; ordinary pages may omit it. */
  sort?: CatalogSort;
};

export type TimelineQuery = {
  libraryIDs?: string[];
  /** Opaque authorization-scoped album predicate; never a response field. */
  albumID?: string;
  /** Bounded typed Boolean catalog predicate; serialized as opaque `expr`. */
  expression?: CatalogExpression;
  text?: string;
  q?: string;
  captureAfter?: string;
  captureBefore?: string;
  sort?: CatalogSort;
  dateBasis?: 'capture' | 'import';
  direction?: 'newest' | 'oldest';
  after?: string;
  before?: string;
  sourceKind?: 'managed' | 'nextcloud_dav' | 'local_readonly';
  sourceID?: string;
  folder?: string;
  location?: 'present' | 'absent';
  tagIDs?: string[];
  tagBranchIDs?: string[];
  analysisTagIDs?: string[];
  analysisTagBranchIDs?: string[];
  favorite?: true;
  ratingMin?: 1 | 2 | 3 | 4 | 5;
  libraryFavorite?: true;
  libraryRatingMin?: 1 | 2 | 3 | 4 | 5;
  limit?: number;
  cursor?: string;
};

/** What somebody sees before downloading an original. */
export type DownloadManifest = {
  asset_id: string;
  revision_id: string;
  filename: string;
  media_type: string;
  bytes: number;
  width: number;
  height: number;
  range_supported: true;
};

export type DeepZoomState = 'queued' | 'processing' | 'ready' | 'cancelled' | 'failed';

export type DeepZoomTileInfo = {
  width: number;
  scaleFactors: number[];
};

// The browser receives only this fixed, authenticated IIIF Image API 3
// descriptor. It carries no object key, source path, original-byte route, or
// public URL.
export type DeepZoomInfo = {
  '@context': 'http://iiif.io/api/image/3/context.json';
  protocol: 'http://iiif.io/api/image';
  type: 'ImageService3';
  profile: 'level0';
  id: string;
  asset_id: string;
  revision_id: string;
  width: number;
  height: number;
  tiles: DeepZoomTileInfo[];
  preferredFormats: ['jpg'];
  state: DeepZoomState;
  tiles_total: number;
  tiles_ready: number;
  created?: boolean;
};

// Cache reclamation is intentionally limited to generated deep-zoom tiles. It
// never addresses an original asset or an ordinary preview.
export type DeepZoomCacheReclaimResult = {
  state: 'queued' | 'deleting' | 'unchanged';
};

export type Fetcher = (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;

export async function getTimeline(
  query: TimelineQuery = {},
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<TimelinePage> {
  const normalizedFilter = normalizeCatalogFilter({
    text: query.text,
    q: query.q,
    captureAfter: query.captureAfter,
    captureBefore: query.captureBefore,
    sort: query.sort,
    tagIDs: query.tagIDs,
    tagBranchIDs: query.tagBranchIDs,
    analysisTagIDs: query.analysisTagIDs,
    analysisTagBranchIDs: query.analysisTagBranchIDs,
    favorite: query.favorite,
    ratingMin: query.ratingMin,
    libraryFavorite: query.libraryFavorite,
    libraryRatingMin: query.libraryRatingMin,
    expression: query.expression
  });
  if ('error' in normalizedFilter) throw new Error(normalizedFilter.error);
  const albumID = query.albumID === undefined ? undefined : normalizeAlbumID(query.albumID);
  if (query.albumID !== undefined && !albumID) throw new Error('Album identity must be a valid UUID.');
  if (albumID && normalizedFilter.filter.expression) {
    throw new Error('Boolean expression cannot be combined with this catalog context.');
  }
  const parameters = new URLSearchParams();
  for (const libraryID of query.libraryIDs ?? []) parameters.append('library_id', libraryID);
  if (albumID) parameters.set('album', albumID);
  if (normalizedFilter.filter.expression) parameters.set('expr', encodeCatalogExpression(normalizedFilter.filter.expression));
  if (normalizedFilter.filter.text) parameters.set('text', normalizedFilter.filter.text);
  if (normalizedFilter.filter.q) parameters.set('q', normalizedFilter.filter.q);
  if (normalizedFilter.filter.captureAfter) parameters.set('capture_after', normalizedFilter.filter.captureAfter);
  if (normalizedFilter.filter.captureBefore) parameters.set('capture_before', normalizedFilter.filter.captureBefore);
  if (normalizedFilter.filter.sort) parameters.set('sort', normalizedFilter.filter.sort);
  if (normalizedFilter.filter.tagIDs?.length) parameters.set('tag', normalizedFilter.filter.tagIDs.join(','));
  if (normalizedFilter.filter.tagBranchIDs?.length) parameters.set('tag_branch', normalizedFilter.filter.tagBranchIDs.join(','));
  if (normalizedFilter.filter.analysisTagIDs?.length) parameters.set('analysis_tag', normalizedFilter.filter.analysisTagIDs.join(','));
  if (normalizedFilter.filter.analysisTagBranchIDs?.length) parameters.set('analysis_tag_branch', normalizedFilter.filter.analysisTagBranchIDs.join(','));
  if (normalizedFilter.filter.favorite) parameters.set('favorite', '1');
  if (normalizedFilter.filter.ratingMin) parameters.set('rating_min', String(normalizedFilter.filter.ratingMin));
  if (normalizedFilter.filter.libraryFavorite) parameters.set('library_favorite', '1');
  if (normalizedFilter.filter.libraryRatingMin) parameters.set('library_rating_min', String(normalizedFilter.filter.libraryRatingMin));
  if (query.dateBasis && query.dateBasis !== 'capture') parameters.set('date_basis', query.dateBasis);
  if (query.direction && query.direction !== 'newest') parameters.set('direction', query.direction);
  if (query.after) parameters.set('after', query.after);
  if (query.before) parameters.set('before', query.before);
  if (query.sourceKind) parameters.set('source_kind', query.sourceKind);
  if (query.sourceID) {
    parameters.set('source_id', query.sourceID);
    if (query.folder) parameters.set('folder', query.folder);
  }
  if (query.location) parameters.set('location', query.location);
  if (query.limit) parameters.set('limit', String(query.limit));
  if (query.cursor) parameters.set('cursor', query.cursor);
  const controller = new AbortController();
  const abortFromCaller = () => controller.abort();
  signal?.addEventListener('abort', abortFromCaller, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = globalThis.setTimeout(() => controller.abort(), 15_000);
  try {
    const suffix = parameters.size ? `?${parameters}` : '';
    const response = await fetcher(`/api/v1/gallery/timeline${suffix}`, {
      headers: {
        Accept: 'application/json',
        'X-Carlina-Capture-Facts': '3'
      },
      credentials: 'same-origin',
      signal: controller.signal
    });
    if (!response.ok) throw apiError(response.status, await response.json().catch(() => undefined));
    const payload: unknown = await response.json();
    if (!isTimelinePage(payload)) throw new Error('The gallery returned an invalid timeline.');
    return payload;
  } finally {
    globalThis.clearTimeout(timeout);
    signal?.removeEventListener('abort', abortFromCaller);
  }
}

export async function getDownloadManifest(
  assetID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  expectedRevisionID?: string
): Promise<DownloadManifest> {
  const controller = new AbortController();
  const abortFromCaller = () => controller.abort();
  signal?.addEventListener('abort', abortFromCaller, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = globalThis.setTimeout(() => controller.abort(), 10_000);
  try {
    const response = await fetcher(
      `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/download-options`,
      {
        headers: { Accept: 'application/json' },
        credentials: 'same-origin',
        signal: controller.signal
      }
    );
    if (!response.ok) throw apiError(response.status, await response.json().catch(() => undefined));
    const payload: unknown = await response.json();
    if (!isDownloadManifest(payload) || payload.asset_id !== assetID ||
      (expectedRevisionID !== undefined && payload.revision_id !== expectedRevisionID)) {
      throw new Error('The gallery returned an invalid download manifest.');
    }
    return payload;
  } finally {
    globalThis.clearTimeout(timeout);
    signal?.removeEventListener('abort', abortFromCaller);
  }
}

export async function prepareDeepZoom(
  assetID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<DeepZoomInfo> {
  return requestDeepZoomInfo(
    `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/deep-zoom/prepare`,
    assetID,
    fetcher,
    {
      method: 'POST',
      headers: {
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-CSRF-Token': csrfToken
      },
      credentials: 'same-origin',
      body: '{}'
    },
    signal
  );
}

export async function getDeepZoomInfo(
  assetID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<DeepZoomInfo> {
  return requestDeepZoomInfo(
    deepZoomInfoURL(assetID),
    assetID,
    fetcher,
    { headers: { Accept: 'application/json' }, credentials: 'same-origin' },
    signal
  );
}

export async function reclaimDeepZoomCache(
  assetID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<DeepZoomCacheReclaimResult> {
  const controller = new AbortController();
  const abortFromCaller = () => controller.abort();
  signal?.addEventListener('abort', abortFromCaller, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = globalThis.setTimeout(() => controller.abort(), 15_000);
  try {
    const response = await fetcher(deepZoomCacheURL(assetID), {
      method: 'DELETE',
      headers: { Accept: 'application/json', 'X-CSRF-Token': csrfToken },
      credentials: 'same-origin',
      signal: controller.signal
    });
    if (!response.ok) throw apiError(response.status, await response.json().catch(() => undefined));
    const payload: unknown = await response.json();
    if (!isDeepZoomCacheReclaimResult(payload)) {
      throw new Error('The gallery returned an invalid original-pixels cache response.');
    }
    return payload;
  } finally {
    globalThis.clearTimeout(timeout);
    signal?.removeEventListener('abort', abortFromCaller);
  }
}

export function originalURL(assetID: string, revisionID?: string): string {
  const base = `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/original`;
  return revisionID ? `${base}?revision_id=${encodeURIComponent(revisionID)}` : base;
}

export function deepZoomServiceURL(assetID: string): string {
  return `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/deep-zoom`;
}

export function deepZoomInfoURL(assetID: string): string {
  return `${deepZoomServiceURL(assetID)}/info.json`;
}

export function deepZoomCacheURL(assetID: string): string {
  return `${deepZoomServiceURL(assetID)}/cache`;
}

export function isDownloadManifest(value: unknown): value is DownloadManifest {
  return (
    hasExactKeys(value, [
      'asset_id',
      'revision_id',
      'filename',
      'media_type',
      'bytes',
      'width',
      'height',
      'range_supported'
    ]) &&
    isUUID(value.asset_id) &&
    isUUID(value.revision_id) &&
    isSafeFilename(value.filename) &&
    isMediaType(value.media_type) &&
    positiveNumberField(value, 'bytes') &&
    positiveNumberField(value, 'width') &&
    positiveNumberField(value, 'height') &&
    value.range_supported === true
  );
}

export function isDeepZoomInfo(value: unknown, expectedAssetID: string): value is DeepZoomInfo {
  if (
    !hasExactKeys(
      value,
      [
        '@context',
        'protocol',
        'type',
        'profile',
        'id',
        'asset_id',
        'revision_id',
        'width',
        'height',
        'tiles',
        'preferredFormats',
        'state',
        'tiles_total',
        'tiles_ready'
      ],
      ['created']
    ) ||
    value['@context'] !== 'http://iiif.io/api/image/3/context.json' ||
    value.protocol !== 'http://iiif.io/api/image' ||
    value.type !== 'ImageService3' ||
    value.profile !== 'level0' ||
    value.id !== deepZoomServiceURL(expectedAssetID) ||
    value.asset_id !== expectedAssetID ||
    !isUUID(value.revision_id) ||
    !positiveIntegerField(value, 'width') ||
    !positiveIntegerField(value, 'height') ||
    !isDeepZoomTiles(value.tiles, value.width, value.height) ||
    !isExactJPEGSoleFormat(value.preferredFormats) ||
    !isDeepZoomState(value.state) ||
    !boundedDeepZoomTileCounts(value.tiles_total, value.tiles_ready) ||
    (value.state === 'ready' && value.tiles_ready !== value.tiles_total) ||
    (value.created !== undefined && typeof value.created !== 'boolean')
  ) {
    return false;
  }
  return true;
}

export function isDeepZoomCacheReclaimResult(value: unknown): value is DeepZoomCacheReclaimResult {
  return hasExactKeys(value, ['state']) && (value.state === 'queued' || value.state === 'deleting' || value.state === 'unchanged');
}

export function isTimelinePage(value: unknown, requireSort = false): value is TimelinePage {
  if (!hasExactKeys(value, ['items'], ['next_cursor', 'sort']) || !Array.isArray(value.items)) return false;
  if (value.next_cursor !== undefined && typeof value.next_cursor !== 'string') return false;
  if (value.sort !== undefined && !isCatalogSort(value.sort)) return false;
  if (requireSort && value.sort === undefined) return false;
  return value.items.every(isTimelineItem);
}

export function isTimelineItem(value: unknown): value is TimelineItem {
  if (
    !hasExactKeys(
      value,
      [
        'asset_id',
        'revision_id',
        'library_id',
        'library_name',
        'filename',
        'width',
        'height',
        'created_at',
        'date_basis',
        'previews'
      ],
      ['captured_at', 'captured_local', 'capture_provenance', 'capture_timezone', 'capture_precision', 'capture_offset_minutes']
    ) ||
    !isRecord(value.previews)
  ) {
    return false;
  }
  return (
    isUUID(value.asset_id) &&
    isUUID(value.revision_id) &&
    isUUID(value.library_id) &&
    stringField(value, 'library_name') &&
    isSafeFilename(value.filename) &&
    positiveNumberField(value, 'width') &&
    positiveNumberField(value, 'height') &&
    isRFC3339Instant(value.created_at) &&
    (value.date_basis === 'capture' || value.date_basis === 'import_fallback' || value.date_basis === 'import') &&
    (value.date_basis !== 'capture' || isRFC3339Instant(value.captured_at)) &&
    (value.captured_at === undefined || isRFC3339Instant(value.captured_at)) &&
    (value.capture_timezone === undefined || isSafeCaptureTimezone(value.capture_timezone)) &&
    (value.capture_precision === undefined || value.capture_precision === 'day' || value.capture_precision === 'second') &&
    (value.capture_offset_minutes === undefined || isCaptureOffsetMinutes(value.capture_offset_minutes)) &&
    hasValidCaptureFacts(value)
  );
}

function hasValidCaptureFacts(value: Record<string, unknown>): boolean {
  const capturedLocal = value.captured_local;
  const provenance = value.capture_provenance;
  if (capturedLocal !== undefined && !isCanonicalLocalCameraTimestamp(capturedLocal)) return false;
  if (provenance !== undefined && !isCaptureProvenance(provenance)) return false;
  if (provenance === undefined) return capturedLocal === undefined;

  switch (provenance) {
    case 'exif_local_unresolved':
      return capturedLocal !== undefined && value.captured_at === undefined && value.date_basis !== 'capture';
    case 'exif_offset':
      return capturedLocal !== undefined && isRFC3339Instant(value.captured_at);
    case 'legacy_resolved':
      return isRFC3339Instant(value.captured_at);
    case 'exif_timezone_resolved':
    case 'filename_timezone_resolved':
      return capturedLocal !== undefined && isRFC3339Instant(value.captured_at) && value.capture_timezone !== undefined;
    case 'source_modified':
      return isRFC3339Instant(value.captured_at) && capturedLocal === undefined;
    case 'exif_timezone_ambiguous':
    case 'exif_timezone_nonexistent':
    case 'filename_local_unresolved':
      return capturedLocal !== undefined && value.captured_at === undefined && value.date_basis !== 'capture';
    case 'user_correction':
      return value.date_basis === 'capture' &&
        capturedLocal !== undefined &&
        isRFC3339Instant(value.captured_at) &&
        isCaptureOffsetMinutes(value.capture_offset_minutes);
  }
}

function isCaptureProvenance(value: unknown): value is CaptureProvenance {
  return value === 'exif_offset' || value === 'exif_local_unresolved' || value === 'legacy_resolved' ||
    value === 'exif_timezone_resolved' || value === 'filename_timezone_resolved' || value === 'source_modified' ||
    value === 'exif_timezone_ambiguous' || value === 'exif_timezone_nonexistent' || value === 'filename_local_unresolved' ||
    value === 'user_correction';
}

function isSafeCaptureTimezone(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 128 &&
    /^[A-Za-z0-9][A-Za-z0-9._+/-]*$/.test(value);
}

function isCaptureOffsetMinutes(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= -840 && value <= 840;
}

function isCanonicalLocalCameraTimestamp(value: unknown): value is string {
  if (typeof value !== 'string') return false;
  const match = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?$/.exec(value);
  if (!match) return false;
  const [, yearText, monthText, dayText, hourText, minuteText, secondText] = match;
  const year = Number(yearText);
  const month = Number(monthText);
  const day = Number(dayText);
  const hour = Number(hourText);
  const minute = Number(minuteText);
  const second = Number(secondText);
  if (year < 1 || month < 1 || month > 12 || hour > 23 || minute > 59 || second > 59) return false;
  const daysInMonth = month === 2
    ? (year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0) ? 29 : 28)
    : [4, 6, 9, 11].includes(month) ? 30 : 31;
  return day >= 1 && day <= daysInMonth;
}

function apiError(status: number, payload: unknown): APIError {
  if (isRecord(payload) && isRecord(payload.error)) {
    const code = typeof payload.error.code === 'string' ? payload.error.code : 'request_failed';
    const message = typeof payload.error.message === 'string' ? payload.error.message : 'The request failed.';
    return new APIError(message, status, code);
  }
  return new APIError('The request failed.', status, 'request_failed');
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function hasExactKeys(value: unknown, required: string[], optional: string[] = []): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const keys = Object.keys(value);
  return required.every((field) => Object.hasOwn(value, field)) && keys.every((field) => required.includes(field) || optional.includes(field));
}

function stringField(value: Record<string, unknown>, field: string): boolean {
  return typeof value[field] === 'string' && value[field].length > 0;
}

function positiveNumberField(value: Record<string, unknown>, field: string): boolean {
  return typeof value[field] === 'number' && Number.isFinite(value[field]) && value[field] > 0;
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value);
}

function isSafeFilename(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 512 && !/[\\/\u0000-\u001f\u007f]/.test(value);
}

function isMediaType(value: unknown): value is string {
  return (
    typeof value === 'string' &&
    /^[!#$%&'*+.^_`|~0-9A-Za-z-]+\/[!#$%&'*+.^_`|~0-9A-Za-z-]+$/.test(value)
  );
}

async function requestDeepZoomInfo(
  path: string,
  assetID: string,
  fetcher: Fetcher,
  init: RequestInit,
  signal?: AbortSignal
): Promise<DeepZoomInfo> {
  const controller = new AbortController();
  const abortFromCaller = () => controller.abort();
  signal?.addEventListener('abort', abortFromCaller, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = globalThis.setTimeout(() => controller.abort(), 15_000);
  try {
    const response = await fetcher(path, { ...init, signal: controller.signal });
    if (!response.ok) throw apiError(response.status, await response.json().catch(() => undefined));
    const payload: unknown = await response.json();
    if (!isDeepZoomInfo(payload, assetID)) {
      throw new Error('The gallery returned an invalid original-pixels descriptor.');
    }
    return payload;
  } finally {
    globalThis.clearTimeout(timeout);
    signal?.removeEventListener('abort', abortFromCaller);
  }
}

function isDeepZoomTiles(value: unknown, width: unknown, height: unknown): value is DeepZoomTileInfo[] {
  if (
    !positiveInteger(width) ||
    !positiveInteger(height) ||
    !Array.isArray(value) ||
    value.length !== 1 ||
    !isRecord(value[0]) ||
    !hasExactKeys(value[0], ['width', 'scaleFactors']) ||
    value[0].width !== 512 ||
    !Array.isArray(value[0].scaleFactors)
  ) {
    return false;
  }
  const expected = expectedDeepZoomScaleFactors(width, height);
  return (
    value[0].scaleFactors.length === expected.length &&
    value[0].scaleFactors.every((factor, index) => factor === expected[index])
  );
}

function expectedDeepZoomScaleFactors(width: number, height: number): number[] {
  const factors: number[] = [];
  for (let factor = 1; ; factor *= 2) {
    factors.push(factor);
    if (Math.ceil(width / factor) <= 512 && Math.ceil(height / factor) <= 512) return factors;
    if (factor > Number.MAX_SAFE_INTEGER / 2) return [];
  }
}

function isExactJPEGSoleFormat(value: unknown): value is ['jpg'] {
  return Array.isArray(value) && value.length === 1 && value[0] === 'jpg';
}

function isDeepZoomState(value: unknown): value is DeepZoomState {
  return value === 'queued' || value === 'processing' || value === 'ready' || value === 'cancelled' || value === 'failed';
}

function boundedDeepZoomTileCounts(total: unknown, ready: unknown): boolean {
  return positiveInteger(total) && total <= 4096 && nonNegativeInteger(ready) && ready <= total;
}

function positiveIntegerField(value: Record<string, unknown>, field: string): boolean {
  return positiveInteger(value[field]);
}

function positiveInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

function nonNegativeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function isRFC3339Instant(value: unknown): value is string {
  if (typeof value !== 'string' || !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(value)) {
    return false;
  }
  return Number.isFinite(Date.parse(value));
}
