import { APIError, type Fetcher } from './auth';
import { isTimelineItem, type TimelineItem } from './gallery';

/**
 * Browser-facing album projections deliberately contain logical identities
 * only.  The server remains authoritative for membership, source visibility,
 * current revisions, and every generation fence.
 */
export type Album = {
  id: string;
  library_id: string;
  name: string;
  archived?: boolean;
  generation: number;
  head_revision_id: string;
  next_ordinal: number;
  created_at: string;
  /** Optional only in the explicitly negotiated album projection v2. */
  cover?: TimelineItem;
};

export type AlbumHistoryEntry = {
  revision_id: string;
  generation: number;
  operation: 'create' | 'rename' | 'archive' | 'reactivate' | 'add' | 'remove';
  ordinal?: number;
  name: string;
  archived?: boolean;
  created_at: string;
  created_by: string;
};

export type AlbumHistoryEntryV2 = Omit<AlbumHistoryEntry, 'operation'> & {
  operation: AlbumHistoryEntry['operation'] | 'set_cover' | 'clear_cover';
};

export type AlbumHistoryEntryV3 = Omit<AlbumHistoryEntryV2, 'operation'> & {
  operation: AlbumHistoryEntryV2['operation'] | 'move_member' | 'set_caption' | 'clear_caption' | 'restore_caption';
};

export type AlbumStatus = {
  album: Album;
  library_generation: number;
  history: AlbumHistoryEntry[];
  replayed?: boolean;
};

export type AlbumStatusV2 = Omit<AlbumStatus, 'history'> & {
  history: AlbumHistoryEntryV2[];
};

export type AlbumStatusV3 = Omit<AlbumStatus, 'history'> & {
  history: AlbumHistoryEntryV3[];
};

export type AlbumPage = {
  albums: Album[];
  library_generation: number;
  next_cursor?: string;
};

export type AlbumItem = {
  ordinal: number;
  item: TimelineItem;
  /** Optional only in the explicitly negotiated album projection v3. */
  caption?: string;
};

export type AlbumItemPage = {
  album: Album;
  items: AlbumItem[];
  next_cursor?: string;
};

export type AlbumItemPageV2 = AlbumItemPage;
export type AlbumItemPageV3 = AlbumItemPage;

export type MemberCaptionHistory = {
  revision_id: string;
  generation: number;
  operation: 'set_caption' | 'clear_caption' | 'restore_caption';
  caption?: string;
  created_at: string;
  created_by: string;
};

export type MemberCaptionStatus = {
  album_id: string;
  asset_id: string;
  generation: number;
  caption?: string;
  caption_revision_id?: string;
  history: MemberCaptionHistory[];
};

export type AssetAlbumMembership = {
  album_id: string;
  name: string;
  archived?: boolean;
  generation: number;
  ordinal: number;
};

export type CreateAlbumCommand = {
  operation: 'create';
  expected_generation: 0;
  name: string;
};

export type ExistingAlbumCommand =
  | { operation: 'rename'; expected_generation: number; name: string }
  | { operation: 'archive' | 'reactivate'; expected_generation: number }
  | { operation: 'add' | 'remove'; expected_generation: number; asset_id: string; revision_id: string }
  | { operation: 'set_cover'; expected_generation: number; asset_id: string; revision_id: string }
  | { operation: 'clear_cover'; expected_generation: number }
  | MoveMemberCommand
  | SetCaptionCommand
  | ClearCaptionCommand
  | RestoreCaptionCommand;

export type SetCaptionCommand = {
  operation: 'set_caption';
  expected_generation: number;
  expected_caption_generation: number;
  asset_id: string;
  revision_id: string;
  caption: string;
};

export type ClearCaptionCommand = {
  operation: 'clear_caption';
  expected_generation: number;
  expected_caption_generation: number;
  asset_id: string;
  revision_id: string;
};

export type RestoreCaptionCommand = {
  operation: 'restore_caption';
  expected_generation: number;
  expected_caption_generation: number;
  asset_id: string;
  revision_id: string;
  restore_caption_revision_id: string;
};

export type MoveMemberCommand = {
  operation: 'move_member';
  expected_generation: number;
  asset_id: string;
  revision_id: string;
  before_ordinal?: number;
};

export type AlbumReorderAction = 'earlier' | 'later' | 'start' | 'end';

export type AlbumRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  idempotencyKey?: string;
};

type AlbumProjection = 1 | 2 | 3;

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const RFC3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;
const SAFE_TEXT = /^[^\u0000-\u001f\u007f]+$/;
const SAFE_CAPTION = /^[^\u0000-\u001f\u007f-\u009f]+$/;

export async function listAlbums(
  libraryID: string,
  cursor = '',
  limit = 60,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  albumCoversEnabled = false,
  albumCaptionsEnabled = false
): Promise<AlbumPage> {
  const query = new URLSearchParams();
  if (cursor) query.set('cursor', cursor);
  query.set('limit', String(limit));
  const payload = await albumRequest(
    fetcher,
    `/api/v1/libraries/${encodeURIComponent(libraryID)}/albums?${query}`,
    { method: 'GET', ...projectionHeaders(albumProjection(albumCoversEnabled, albumCaptionsEnabled)) },
    signal
  );
  if (albumCaptionsEnabled) {
    if (!isAlbumPageV3(payload)) throw new Error('The albums response is invalid.');
    return payload;
  }
  if (albumCoversEnabled) {
    if (!isAlbumPageV2(payload)) throw new Error('The albums response is invalid.');
    return payload;
  }
  if (!isAlbumPage(payload)) throw new Error('The albums response is invalid.');
  return payload;
}

export async function getAlbumStatus(
  albumID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  albumCoversEnabled = false,
  albumCaptionsEnabled = false
): Promise<AlbumStatus | AlbumStatusV2 | AlbumStatusV3> {
  const payload = await albumRequest(
    fetcher,
    `/api/v1/albums/${encodeURIComponent(albumID)}`,
    { method: 'GET', ...projectionHeaders(albumProjection(albumCoversEnabled, albumCaptionsEnabled)) },
    signal
  );
  if (albumCaptionsEnabled) {
    if (!isAlbumStatusV3(payload)) throw new Error('The album status response is invalid.');
    return payload;
  }
  if (albumCoversEnabled) {
    if (!isAlbumStatusV2(payload)) throw new Error('The album status response is invalid.');
    return payload;
  }
  if (!isAlbumStatus(payload)) throw new Error('The album status response is invalid.');
  return payload;
}

export async function getAlbumItems(
  albumID: string,
  cursor = '',
  limit = 60,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  albumCoversEnabled = false,
  albumCaptionsEnabled = false
): Promise<AlbumItemPage> {
  const query = new URLSearchParams();
  if (cursor) query.set('cursor', cursor);
  query.set('limit', String(limit));
  const payload = await albumRequest(
    fetcher,
    `/api/v1/albums/${encodeURIComponent(albumID)}/items?${query}`,
    { method: 'GET', ...projectionHeaders(albumProjection(albumCoversEnabled, albumCaptionsEnabled)) },
    signal
  );
  if (albumCaptionsEnabled) {
    if (!isAlbumItemPageV3(payload)) throw new Error('The album items response is invalid.');
    return payload;
  }
  if (albumCoversEnabled) {
    if (!isAlbumItemPageV2(payload)) throw new Error('The album items response is invalid.');
    return payload;
  }
  if (!isAlbumItemPage(payload)) throw new Error('The album items response is invalid.');
  return payload;
}

export async function getAlbumCaptionStatus(
  albumID: string,
  assetID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<MemberCaptionStatus> {
  const payload = await albumRequest(
    fetcher,
    `/api/v1/albums/${encodeURIComponent(albumID)}/items/${encodeURIComponent(assetID)}/caption`,
    { method: 'GET' },
    signal
  );
  if (!isMemberCaptionStatus(payload)) throw new Error('The album caption response is invalid.');
  return payload;
}

export async function getAssetAlbumMemberships(
  assetID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<AssetAlbumMembership[]> {
  const payload = await albumRequest(
    fetcher,
    `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/albums`,
    { method: 'GET' },
    signal
  );
  if (!isAssetAlbumMemberships(payload)) throw new Error('The asset albums response is invalid.');
  return payload;
}

export async function createAlbum(
  libraryID: string,
  name: string,
  csrfToken: string,
  options: AlbumRequestOptions = {}
): Promise<AlbumStatus> {
  return sendAlbumCommand(
    `/api/v1/libraries/${encodeURIComponent(libraryID)}/albums/commands`,
    { operation: 'create', expected_generation: 0, name },
    csrfToken,
    options
  );
}

export async function updateAlbum(
  albumID: string,
  command: ExistingAlbumCommand,
  csrfToken: string,
  options: AlbumRequestOptions = {}
): Promise<AlbumStatus> {
  return sendAlbumCommand(
    `/api/v1/albums/${encodeURIComponent(albumID)}/commands`,
    command,
    csrfToken,
    options
  );
}

async function sendAlbumCommand(
  input: RequestInfo | URL,
  command: CreateAlbumCommand | ExistingAlbumCommand,
  csrfToken: string,
  options: AlbumRequestOptions
): Promise<AlbumStatus> {
  if (command.operation === 'set_caption' && !isCaption(command.caption)) {
    throw new APIError('The album caption is invalid.', 400, 'invalid_album_input');
  }
  const payload = await albumRequest(
    options.fetcher ?? fetch,
    input,
    {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'X-CSRF-Token': csrfToken,
        'Idempotency-Key': options.idempotencyKey ?? newIdempotencyKey()
      },
      body: JSON.stringify(command)
    },
    options.signal
  );
  if (!isAlbumStatus(payload)) throw new Error('The album command response is invalid.');
  return payload;
}

function newIdempotencyKey(): string {
  if (typeof globalThis.crypto?.randomUUID === 'function') return globalThis.crypto.randomUUID();
  return `album-${Date.now()}-${Math.random().toString(36).slice(2)}`;
}

async function albumRequest(
  fetcher: Fetcher,
  input: RequestInfo | URL,
  init: RequestInit,
  signal?: AbortSignal
): Promise<unknown> {
  const controller = new AbortController();
  const abortFromCaller = () => controller.abort();
  signal?.addEventListener('abort', abortFromCaller, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = globalThis.setTimeout(() => controller.abort(), 15_000);
  try {
    const response = await fetcher(input, {
      credentials: 'same-origin',
      cache: 'no-store',
      ...init,
      headers: { Accept: 'application/json', ...init.headers },
      signal: controller.signal
    });
    if (!response.ok) throw albumAPIError(response.status, await response.json().catch(() => undefined));
    const payload: unknown = await response.json();
    return payload;
  } finally {
    globalThis.clearTimeout(timeout);
    signal?.removeEventListener('abort', abortFromCaller);
  }
}

export function isAlbumPage(value: unknown): value is AlbumPage {
  return isRecord(value) && hasExactKeys(value, ['albums', 'library_generation'], ['next_cursor']) &&
    isGeneration(value.library_generation) &&
    Array.isArray(value.albums) && value.albums.every((album) => isAlbum(album, false)) &&
    optionalCursor(value.next_cursor);
}

/** Strictly validates the explicitly negotiated v2 album projection. */
export function isAlbumPageV2(value: unknown): value is AlbumPage {
  return isRecord(value) && hasExactKeys(value, ['albums', 'library_generation'], ['next_cursor']) &&
    isGeneration(value.library_generation) &&
    Array.isArray(value.albums) && value.albums.every((album) => isAlbum(album, true)) &&
    optionalCursor(value.next_cursor);
}

/** Strictly validates the explicitly negotiated v3 caption projection. */
export function isAlbumPageV3(value: unknown): value is AlbumPage {
  return isRecord(value) && hasExactKeys(value, ['albums', 'library_generation'], ['next_cursor']) &&
    isGeneration(value.library_generation) &&
    Array.isArray(value.albums) && value.albums.every((album) => isAlbum(album, true)) &&
    optionalCursor(value.next_cursor);
}

export function isAlbumStatus(value: unknown): value is AlbumStatus {
  return isRecord(value) && hasExactKeys(value, ['album', 'library_generation', 'history'], ['replayed']) &&
    isAlbum(value.album, false) && isGeneration(value.library_generation) &&
    Array.isArray(value.history) && value.history.every((entry) => isAlbumHistoryEntry(entry)) &&
    (value.replayed === undefined || typeof value.replayed === 'boolean');
}

/** Strictly validates the explicitly negotiated v2 album projection. */
export function isAlbumStatusV2(value: unknown): value is AlbumStatusV2 {
  return isRecord(value) && hasExactKeys(value, ['album', 'library_generation', 'history'], ['replayed']) &&
    isAlbum(value.album, true) && isGeneration(value.library_generation) &&
    Array.isArray(value.history) && value.history.every((entry) => isAlbumHistoryEntry(entry, true)) &&
    (value.replayed === undefined || typeof value.replayed === 'boolean');
}

/** Strictly validates the explicitly negotiated v3 caption projection. */
export function isAlbumStatusV3(value: unknown): value is AlbumStatusV3 {
  return isRecord(value) && hasExactKeys(value, ['album', 'library_generation', 'history'], ['replayed']) &&
    isAlbum(value.album, true) && isGeneration(value.library_generation) &&
    Array.isArray(value.history) && value.history.every((entry) => isAlbumHistoryEntry(entry, true, true)) &&
    (value.replayed === undefined || typeof value.replayed === 'boolean');
}

export function isAlbumItemPage(value: unknown): value is AlbumItemPage {
  return isRecord(value) && hasExactKeys(value, ['album', 'items'], ['next_cursor']) &&
    isAlbum(value.album, false) && Array.isArray(value.items) && value.items.every((entry) => isAlbumItem(entry, false)) &&
    optionalCursor(value.next_cursor);
}

/** Album item projection v2 may contain covers but never caption fields. */
export function isAlbumItemPageV2(value: unknown): value is AlbumItemPageV2 {
  return isRecord(value) && hasExactKeys(value, ['album', 'items'], ['next_cursor']) &&
    isAlbum(value.album, true) && Array.isArray(value.items) && value.items.every((entry) => isAlbumItem(entry, false)) &&
    optionalCursor(value.next_cursor);
}

/** Album item projection v3 adds only a current safe caption to each item. */
export function isAlbumItemPageV3(value: unknown): value is AlbumItemPageV3 {
  return isRecord(value) && hasExactKeys(value, ['album', 'items'], ['next_cursor']) &&
    isAlbum(value.album, true) && Array.isArray(value.items) && value.items.every((entry) => isAlbumItem(entry, true)) &&
    optionalCursor(value.next_cursor);
}

export function isMemberCaptionStatus(value: unknown): value is MemberCaptionStatus {
  return isRecord(value) && hasExactKeys(value, ['album_id', 'asset_id', 'generation', 'history'], ['caption', 'caption_revision_id']) &&
    isUUID(value.album_id) && isUUID(value.asset_id) && isGeneration(value.generation) &&
    (value.caption === undefined || isCaption(value.caption)) &&
    (value.caption_revision_id === undefined || isUUID(value.caption_revision_id)) &&
    Array.isArray(value.history) && value.history.every(isMemberCaptionHistory);
}

export function isAssetAlbumMemberships(value: unknown): value is AssetAlbumMembership[] {
  return Array.isArray(value) && value.every(isAssetAlbumMembership);
}

function isAlbum(value: unknown, allowCover: boolean): value is Album {
  const optionalKeys = allowCover ? ['archived', 'cover'] : ['archived'];
  return isRecord(value) && hasExactKeys(
    value,
    ['id', 'library_id', 'name', 'generation', 'head_revision_id', 'next_ordinal', 'created_at'],
    optionalKeys
  ) && isUUID(value.id) && isUUID(value.library_id) && isName(value.name) &&
    isPositiveGeneration(value.generation) && isUUID(value.head_revision_id) &&
    isOrdinal(value.next_ordinal) && isRFC3339(value.created_at) &&
    (value.archived === undefined || typeof value.archived === 'boolean') &&
    (!allowCover || value.cover === undefined || isTimelineItem(value.cover));
}

function isAlbumHistoryEntry(value: unknown, allowCoverOperations = false, allowCaptionOperations = false): value is AlbumHistoryEntry | AlbumHistoryEntryV2 | AlbumHistoryEntryV3 {
  return isRecord(value) && hasExactKeys(
    value,
    ['revision_id', 'generation', 'operation', 'name', 'created_at', 'created_by'],
    ['ordinal', 'archived']
  ) && isUUID(value.revision_id) && isPositiveGeneration(value.generation) &&
    (['create', 'rename', 'archive', 'reactivate', 'add', 'remove'].includes(String(value.operation)) ||
      (allowCoverOperations && ['set_cover', 'clear_cover'].includes(String(value.operation))) ||
      (allowCaptionOperations && ['move_member', 'set_caption', 'clear_caption', 'restore_caption'].includes(String(value.operation)))) &&
    isName(value.name) && isRFC3339(value.created_at) && isSafeText(value.created_by, 200) &&
    (value.ordinal === undefined || isOrdinal(value.ordinal)) &&
    (value.archived === undefined || typeof value.archived === 'boolean');
}

function isAlbumItem(value: unknown, allowCaption = false): value is AlbumItem {
  return isRecord(value) && hasExactKeys(value, ['ordinal', 'item'], allowCaption ? ['caption'] : []) &&
    isOrdinal(value.ordinal) && isTimelineItem(value.item) &&
    (!allowCaption || (value.caption === undefined || isCaption(value.caption)));
}

function isMemberCaptionHistory(value: unknown): value is MemberCaptionHistory {
  return isRecord(value) && hasExactKeys(value, ['revision_id', 'generation', 'operation', 'created_at', 'created_by'], ['caption']) &&
    isUUID(value.revision_id) && isPositiveGeneration(value.generation) &&
    ['set_caption', 'clear_caption', 'restore_caption'].includes(String(value.operation)) &&
    (value.caption === undefined || isCaption(value.caption)) &&
    isRFC3339(value.created_at) && isSafeText(value.created_by, 200);
}

function isAssetAlbumMembership(value: unknown): value is AssetAlbumMembership {
  return isRecord(value) && hasExactKeys(value, ['album_id', 'name', 'generation', 'ordinal'], ['archived']) &&
    isUUID(value.album_id) && isName(value.name) && isPositiveGeneration(value.generation) &&
    isOrdinal(value.ordinal) && (value.archived === undefined || typeof value.archived === 'boolean');
}

function isGeneration(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function isPositiveGeneration(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 1;
}

function isOrdinal(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 1;
}

function isName(value: unknown): value is string {
  return isSafeText(value, 160) && value.trim().length > 0;
}

function isCaption(value: unknown): value is string {
  return typeof value === 'string' && captionCodePointLength(value) > 0 && captionCodePointLength(value) <= 1000 && SAFE_CAPTION.test(value);
}

/** Go validates captions by Unicode code points, not UTF-16 code units. */
export function captionCodePointLength(value: string): number {
  return Array.from(value).length;
}

/**
 * Computes the server's keyset-safe insertion point for a visible item.
 * `null` means the control is a no-op or cannot be resolved from the loaded
 * page. `undefined` is an intentional end-of-album insertion point.
 */
export function reorderBeforeOrdinal(
  items: AlbumItem[],
  index: number,
  action: AlbumReorderAction,
  hasNextPage: boolean
): number | undefined | null {
  if (index < 0 || index >= items.length) return null;
  if (action === 'start') return index === 0 ? null : items[0].ordinal;
  if (action === 'earlier') return index === 0 ? null : items[index - 1].ordinal;
  if (action === 'end') return index === items.length - 1 && !hasNextPage ? null : undefined;
  if (index + 1 >= items.length) return null;
  if (index + 2 < items.length) return items[index + 2].ordinal;
  return hasNextPage ? null : undefined;
}

function isSafeText(value: unknown, maximum: number): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= maximum && SAFE_TEXT.test(value);
}

function isRFC3339(value: unknown): value is string {
  return typeof value === 'string' && RFC3339.test(value) && !Number.isNaN(Date.parse(value));
}

function optionalCursor(value: unknown): boolean {
  return value === undefined || (typeof value === 'string' && value.length > 0 && value.length <= 4096 && SAFE_TEXT.test(value));
}

function hasExactKeys(value: unknown, required: string[], optional: string[] = []): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const keys = Object.keys(value);
  return required.every((key) => Object.hasOwn(value, key)) && keys.every((key) => required.includes(key) || optional.includes(key));
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && UUID.test(value);
}

function albumProjection(coversEnabled: boolean, captionsEnabled: boolean): AlbumProjection {
  return captionsEnabled ? 3 : coversEnabled ? 2 : 1;
}

function projectionHeaders(projection: AlbumProjection): RequestInit {
  return projection === 1 ? {} : { headers: { 'X-Carlina-Album-Projection': String(projection) } };
}

function albumAPIError(status: number, payload: unknown): APIError {
  if (isRecord(payload) && isRecord(payload.error)) {
    const code = typeof payload.error.code === 'string' ? payload.error.code : 'request_failed';
    const message = typeof payload.error.message === 'string' ? payload.error.message : 'The album request failed.';
    return new APIError(message, status, code);
  }
  return new APIError('The album request failed.', status, 'request_failed');
}

export function albumErrorMessage(error: unknown): string {
  if (error instanceof APIError) {
    if (error.status === 401) return 'Your session has expired. Sign in again to manage albums.';
    if (error.status === 403) return 'Your current library role cannot perform that album action.';
    if (error.status === 404) return 'That album or photograph is no longer available.';
    if (error.status === 409) return 'This album changed elsewhere. Reloading its current state…';
    if (error.status === 503) return 'Albums are temporarily unavailable. Try again shortly.';
  }
  if (error instanceof DOMException && error.name === 'AbortError') return '';
  return 'The album request could not be completed. Try again.';
}
