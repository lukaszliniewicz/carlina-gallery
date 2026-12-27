import { APIError, type Fetcher } from './auth';
import { isRetentionState, type RetentionState } from './retention';

/** The only lifecycle states admitted by the metadata-only Trash projection. */
export type TrashLifecycleState = 'trash_pending' | 'trashed' | 'restore_pending';

export type TrashItem = {
  asset_id: string;
  current_revision_id: string;
  library_id: string;
  library_name: string;
  filename: string;
  width?: number;
  height?: number;
  trashed_at: string;
  lifecycle_state: TrashLifecycleState;
  /** Optional for rolling compatibility with pre-retention Trash projections. */
  retention_state?: RetentionState;
  generation: number;
};

export type TrashPage = {
  items: TrashItem[];
  next_cursor?: string;
};

export type TrashQuery = {
  libraryIDs?: string[];
  limit?: number;
  cursor?: string;
};

export type TrashErrorCode =
  | 'request_failed'
  | 'invalid_trash_query'
  | 'invalid_trash_page'
  | 'trash_view_disabled'
  | 'trash_access_denied'
  | 'trash_access_forbidden'
  | 'trash_query_failed'
  | 'trash_conflict'
  | 'trash_unavailable';

/** Browser-safe errors for the Trash surface; provider details never cross it. */
export class TrashError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: TrashErrorCode,
    message = 'The Trash view could not be loaded.'
  ) {
    super(message);
    this.name = 'TrashError';
  }
}

export function trashErrorMessage(error: unknown): string {
  if (error instanceof TrashError || error instanceof APIError) {
    if (error.status === 401) return 'Your session has expired. Sign in again, then try again.';
    if (error.status === 403 || error.code === 'trash_access_denied' || error.code === 'trash_access_forbidden') {
      return 'Your account cannot view this Trash list.';
    }
    if (error.status === 404 || error.code === 'trash_view_disabled') {
      return 'The Trash view is not available for this installation.';
    }
    if (error.status === 409 || error.code === 'trash_conflict') {
      return 'This Trash item changed elsewhere. Reload the current status before trying again.';
    }
    if (error.status === 503 || error.code === 'trash_unavailable' || error.code === 'trash_query_failed') {
      return 'The Trash list is temporarily unavailable. Please try again shortly.';
    }
  }
  return 'The Trash list could not be loaded. Please try again.';
}

/** Returns the canonical repeated-library query without exposing any private identity. */
export function trashQueryString(query: TrashQuery = {}): string {
  const parameters = new URLSearchParams();
  for (const libraryID of query.libraryIDs ?? []) {
    if (!isSafeQueryText(libraryID)) throw new TrashError(400, 'invalid_trash_query');
    parameters.append('library_id', libraryID);
  }
  if (query.limit !== undefined) {
    if (!isPositiveSafeInteger(query.limit) || query.limit > 200) {
      throw new TrashError(400, 'invalid_trash_query');
    }
    parameters.set('limit', String(query.limit));
  }
  if (query.cursor !== undefined) {
    if (!isOpaqueString(query.cursor)) throw new TrashError(400, 'invalid_trash_query');
    parameters.set('cursor', query.cursor);
  }
  return parameters.toString();
}

export function trashURL(query: TrashQuery = {}): string {
  const queryString = trashQueryString(query);
  return `/api/v1/gallery/trash${queryString ? `?${queryString}` : ''}`;
}

export async function getTrash(
  query: TrashQuery = {},
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<TrashPage> {
  const controller = withTimeout(signal, 15_000);
  try {
    const response = await fetcher(trashURL(query), {
      headers: { Accept: 'application/json' },
      credentials: 'same-origin',
      cache: 'no-store',
      signal: controller.signal
    });
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw trashError(response.status, payload);
    if (!isTrashPage(payload)) throw new TrashError(200, 'invalid_trash_page');
    return payload;
  } finally {
    controller.dispose();
  }
}

export function isTrashPage(value: unknown): value is TrashPage {
  if (!hasExactKeys(value, ['items'], ['next_cursor'])) return false;
  if (!Array.isArray(value.items) || !value.items.every(isTrashItem)) return false;
  return value.next_cursor === undefined || isOpaqueString(value.next_cursor);
}

export function isTrashItem(value: unknown): value is TrashItem {
  if (!hasExactKeys(
    value,
    ['asset_id', 'current_revision_id', 'library_id', 'library_name', 'filename', 'trashed_at', 'lifecycle_state', 'generation'],
    ['width', 'height', 'retention_state']
  )) return false;
  return (
    isUUID(value.asset_id) &&
    isUUID(value.current_revision_id) &&
    isUUID(value.library_id) &&
    isDisplayText(value.library_name) &&
    isDisplayText(value.filename, 4096) &&
    (value.width === undefined || isPositiveSafeInteger(value.width)) &&
    (value.height === undefined || isPositiveSafeInteger(value.height)) &&
    isRFC3339Instant(value.trashed_at) &&
    isTrashLifecycleState(value.lifecycle_state) &&
    (value.retention_state === undefined || isRetentionState(value.retention_state)) &&
    isNonnegativeSafeInteger(value.generation)
  );
}

function isTrashLifecycleState(value: unknown): value is TrashLifecycleState {
  return value === 'trash_pending' || value === 'trashed' || value === 'restore_pending';
}

function trashError(status: number, payload: unknown): TrashError {
  const rawCode = isRecord(payload) && isRecord(payload.error) && typeof payload.error.code === 'string'
    ? payload.error.code
    : '';
  const code = isTrashErrorCode(rawCode) ? rawCode : status === 403 ? 'trash_access_denied' : status === 503 ? 'trash_unavailable' : 'request_failed';
  return new TrashError(status, code);
}

function isTrashErrorCode(value: string): value is TrashErrorCode {
  return value === 'request_failed' || value === 'invalid_trash_query' || value === 'invalid_trash_page' ||
    value === 'trash_view_disabled' || value === 'trash_access_denied' || value === 'trash_access_forbidden' ||
    value === 'trash_query_failed' || value === 'trash_conflict' || value === 'trash_unavailable';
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
  return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value);
}

function isPositiveSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

function isNonnegativeSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function isDisplayText(value: unknown, maxLength = 512): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= maxLength && !/[\u0000-\u001f\u007f]/.test(value);
}

function isSafeQueryText(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 512 && !/[\u0000-\u001f\u007f]/.test(value);
}

function isOpaqueString(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 4096 && !/[\u0000-\u001f\u007f]/.test(value);
}

function isRFC3339Instant(value: unknown): value is string {
  return typeof value === 'string' && value.length <= 40 &&
    /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(value) &&
    Number.isFinite(Date.parse(value));
}

function withTimeout(signal: AbortSignal | undefined, timeoutMS: number) {
  const controller = new AbortController();
  const abort = () => controller.abort();
  signal?.addEventListener('abort', abort, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = globalThis.setTimeout(() => controller.abort(), timeoutMS);
  return {
    signal: controller.signal,
    dispose: () => {
      globalThis.clearTimeout(timeout);
      signal?.removeEventListener('abort', abort);
    }
  };
}

async function readJSON(response: Response): Promise<unknown> {
  try { return await response.json(); } catch { return undefined; }
}
