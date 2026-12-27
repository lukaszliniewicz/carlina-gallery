import { APIError, type Fetcher } from './auth';

/**
 * Browser-safe projection of the current collaborative library assertion.
 *
 * Library assertions intentionally use the same complete snapshot shape as
 * private preferences, but live behind a separate route and capability.  The
 * two authorities are never merged in the browser.
 */
export type LibraryPreferenceOperation = 'set' | 'clear' | 'restore';

export type LibraryPreferenceHistoryEntry = {
  preference_revision_id: string;
  generation: number;
  operation: LibraryPreferenceOperation;
  favorite: boolean;
  rating: 1 | 2 | 3 | 4 | 5 | null;
  created_at: string;
  created_by: string;
};

export type LibraryPreferenceStatus = {
  asset_id: string;
  current_revision_id: string;
  library_id: string;
  generation: number;
  preference_revision_id: string | null;
  favorite: boolean;
  rating: 1 | 2 | 3 | 4 | 5 | null;
  /** Stars in the file, or -1 for a rejected photo, as long as no person has rated it. */
  file_rating?: -1 | 1 | 2 | 3 | 4 | 5;
  history: LibraryPreferenceHistoryEntry[];
  editable: boolean;
  replayed?: boolean;
};

export type LibraryPreferenceSetCommand = {
  expected_revision_id: string;
  expected_generation: number;
  operation: 'set';
  favorite: boolean;
  rating: 1 | 2 | 3 | 4 | 5 | null;
};

export type LibraryPreferenceClearCommand = {
  expected_revision_id: string;
  expected_generation: number;
  operation: 'clear';
};

export type LibraryPreferenceRestoreCommand = {
  expected_revision_id: string;
  expected_generation: number;
  operation: 'restore';
  restore_preference_revision_id: string;
};

export type LibraryPreferenceCommand =
  | LibraryPreferenceSetCommand
  | LibraryPreferenceClearCommand
  | LibraryPreferenceRestoreCommand;

export type LibraryPreferenceRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  idempotencyKey?: string;
};

export class LibraryPreferenceError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: string,
    message = 'The library preference request could not be completed.'
  ) {
    super(message);
    this.name = 'LibraryPreferenceError';
  }
}

export function libraryPreferenceErrorMessage(error: unknown): string {
  if (error instanceof LibraryPreferenceError || error instanceof APIError) {
    if (error.status === 401) return 'Your session has expired. Sign in again, then try again.';
    if (error.status === 403) return 'Your account cannot edit this library selection.';
    if (error.status === 404) return 'This photograph is no longer available for library preferences.';
    if (error.status === 409 || error.code === 'library_preferences_conflict') {
      return 'This photograph changed elsewhere. Reloading its current library selection…';
    }
    if (error.status === 400) return 'Choose a valid library favorite or rating.';
  }
  return 'The library preference request could not be completed. Please try again.';
}

export function isLibraryPreferenceConflict(error: unknown): boolean {
  return (error instanceof LibraryPreferenceError || error instanceof APIError) &&
    (error.status === 409 || error.code === 'library_preferences_conflict');
}

export async function getLibraryPreferences(
  assetID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  timeoutMS = 10_000
): Promise<LibraryPreferenceStatus> {
  const controller = withTimeout(signal, timeoutMS);
  try {
    const response = await fetcher(
      `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/library-preferences`,
      {
        headers: { Accept: 'application/json' },
        credentials: 'same-origin',
        cache: 'no-store',
        signal: controller.signal
      }
    );
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw libraryPreferenceError(response.status, payload);
    if (!isLibraryPreferenceStatus(payload, assetID)) {
      throw new LibraryPreferenceError(200, 'invalid_library_preference_status');
    }
    return payload;
  } finally {
    controller.dispose();
  }
}

export async function updateLibraryPreferences(
  assetID: string,
  command: LibraryPreferenceCommand,
  csrfToken: string,
  options: LibraryPreferenceRequestOptions = {}
): Promise<LibraryPreferenceStatus> {
  if (!isLibraryPreferenceCommand(command)) throw new LibraryPreferenceError(400, 'invalid_library_preference_command');
  const idempotencyKey = options.idempotencyKey ?? createLibraryPreferenceIdempotencyKey();
  if (!isSafeIdempotencyKey(idempotencyKey)) throw new LibraryPreferenceError(400, 'invalid_idempotency_key');
  const controller = withTimeout(options.signal, 10_000);
  try {
    const response = await (options.fetcher ?? fetch)(
      `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/library-preferences/commands`,
      {
        method: 'POST',
        headers: {
          Accept: 'application/json',
          'Content-Type': 'application/json',
          'X-CSRF-Token': csrfToken,
          'Idempotency-Key': idempotencyKey
        },
        credentials: 'same-origin',
        cache: 'no-store',
        body: JSON.stringify(command),
        signal: controller.signal
      }
    );
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw libraryPreferenceError(response.status, payload);
    if (!isLibraryPreferenceStatus(payload, assetID)) {
      throw new LibraryPreferenceError(200, 'invalid_library_preference_status');
    }
    return payload;
  } finally {
    controller.dispose();
  }
}

export function isLibraryPreferenceStatus(value: unknown, expectedAssetID?: string): value is LibraryPreferenceStatus {
  if (!hasExactKeys(
    value,
    ['asset_id', 'current_revision_id', 'library_id', 'generation', 'preference_revision_id', 'favorite', 'rating', 'history', 'editable'],
    ['replayed', 'file_rating']
  )) return false;
  if (
    !isUUID(value.asset_id) ||
    (expectedAssetID !== undefined && value.asset_id !== expectedAssetID) ||
    !isUUID(value.current_revision_id) ||
    !isUUID(value.library_id) ||
    !isNonnegativeSafeInteger(value.generation) ||
    (value.preference_revision_id !== null && !isUUID(value.preference_revision_id)) ||
    typeof value.favorite !== 'boolean' ||
    !isRatingOrNull(value.rating) ||
    (value.file_rating !== undefined && value.file_rating !== -1 && (value.file_rating === null || !isRatingOrNull(value.file_rating))) ||
    !Array.isArray(value.history) ||
    value.history.length > 50 ||
    !value.history.every(isLibraryPreferenceHistoryEntry) ||
    typeof value.editable !== 'boolean' ||
    (value.replayed !== undefined && typeof value.replayed !== 'boolean')
  ) return false;
  if (value.generation === 0 && (value.preference_revision_id !== null || value.history.length !== 0 || value.favorite || value.rating !== null)) return false;
  const generation = value.generation;
  if (generation > 0 && value.preference_revision_id === null) return false;
  return value.history.every((entry) => entry.generation <= generation);
}

export function isLibraryPreferenceHistoryEntry(value: unknown): value is LibraryPreferenceHistoryEntry {
  if (!hasExactKeys(value, ['preference_revision_id', 'generation', 'operation', 'favorite', 'rating', 'created_at', 'created_by'])) return false;
  return (
    isUUID(value.preference_revision_id) &&
    isPositiveSafeInteger(value.generation) &&
    (value.operation === 'set' || value.operation === 'clear' || value.operation === 'restore') &&
    typeof value.favorite === 'boolean' &&
    isRatingOrNull(value.rating) &&
    isRFC3339Instant(value.created_at) &&
    isSafeActorText(value.created_by)
  );
}

export function isLibraryPreferenceCommand(value: unknown): value is LibraryPreferenceCommand {
  if (!isRecord(value) || !isUUID(value.expected_revision_id) || !isNonnegativeSafeInteger(value.expected_generation)) return false;
  if (value.operation === 'set') {
    return hasExactKeys(value, ['expected_revision_id', 'expected_generation', 'operation', 'favorite', 'rating']) &&
      typeof value.favorite === 'boolean' && isRatingOrNull(value.rating) &&
      (value.favorite || value.rating !== null);
  }
  if (value.operation === 'clear') return hasExactKeys(value, ['expected_revision_id', 'expected_generation', 'operation']);
  return value.operation === 'restore' &&
    hasExactKeys(value, ['expected_revision_id', 'expected_generation', 'operation', 'restore_preference_revision_id']) &&
    isUUID(value.restore_preference_revision_id);
}

export function createLibraryPreferenceIdempotencyKey(): string {
  if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
  throw new Error('Secure idempotency keys are unavailable.');
}

function libraryPreferenceError(status: number, payload: unknown): LibraryPreferenceError {
  const code = isRecord(payload) && isRecord(payload.error) && typeof payload.error.code === 'string' ? payload.error.code : 'request_failed';
  const message = isRecord(payload) && isRecord(payload.error) && typeof payload.error.message === 'string' ? payload.error.message : undefined;
  return new LibraryPreferenceError(status, code, message);
}

function readJSON(response: Response): Promise<unknown> {
  return response.json().catch(() => undefined);
}

function withTimeout(signal: AbortSignal | undefined, timeoutMS: number) {
  const controller = new AbortController();
  const abortFromCaller = () => controller.abort();
  signal?.addEventListener('abort', abortFromCaller, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = globalThis.setTimeout(() => controller.abort(), timeoutMS);
  return {
    signal: controller.signal,
    dispose: () => {
      globalThis.clearTimeout(timeout);
      signal?.removeEventListener('abort', abortFromCaller);
    }
  };
}

function isSafeIdempotencyKey(value: unknown): value is string {
  return typeof value === 'string' && value.length >= 8 && value.length <= 200 && /^[A-Za-z0-9._~-]+$/.test(value);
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

function isRatingOrNull(value: unknown): value is 1 | 2 | 3 | 4 | 5 | null {
  return value === null || value === 1 || value === 2 || value === 3 || value === 4 || value === 5;
}

function isPositiveSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

function isNonnegativeSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function isRFC3339Instant(value: unknown): value is string {
  return typeof value === 'string' && value.length <= 40 &&
    /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(value) &&
    Number.isFinite(Date.parse(value));
}

function isSafeActorText(value: unknown): value is string {
  if (typeof value !== 'string' || value.trim() !== value) return false;
  const length = [...value].length;
  return length > 0 && length <= 200 && new TextEncoder().encode(value).length <= 800 && !/[\u0000-\u001f\u007f-\u009f]/u.test(value);
}
