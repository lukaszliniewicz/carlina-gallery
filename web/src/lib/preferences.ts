import { APIError, type Fetcher } from './auth';

/**
 * Browser-safe projection of the current user's private photo assertion.
 * Logical asset identity is used for the route, while every command is fenced
 * to the current byte revision returned by the catalogue.
 */
export type PreferenceOperation = 'set' | 'clear' | 'restore';

export type PreferenceHistoryEntry = {
  preference_revision_id: string;
  generation: number;
  operation: PreferenceOperation;
  favorite: boolean;
  rating: 1 | 2 | 3 | 4 | 5 | null;
  created_at: string;
  created_by: string;
};

export type PreferenceStatus = {
  asset_id: string;
  current_revision_id: string;
  library_id: string;
  generation: number;
  preference_revision_id: string | null;
  favorite: boolean;
  rating: 1 | 2 | 3 | 4 | 5 | null;
  history: PreferenceHistoryEntry[];
  replayed?: boolean;
};

export type PreferenceSetCommand = {
  expected_revision_id: string;
  expected_generation: number;
  operation: 'set';
  favorite: boolean;
  rating: 1 | 2 | 3 | 4 | 5 | null;
};

export type PreferenceClearCommand = {
  expected_revision_id: string;
  expected_generation: number;
  operation: 'clear';
};

export type PreferenceRestoreCommand = {
  expected_revision_id: string;
  expected_generation: number;
  operation: 'restore';
  restore_preference_revision_id: string;
};

export type PreferenceCommand = PreferenceSetCommand | PreferenceClearCommand | PreferenceRestoreCommand;

export type PreferenceRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  idempotencyKey?: string;
};

export class PreferenceError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: string,
    message = 'The photo preference request could not be completed.'
  ) {
    super(message);
    this.name = 'PreferenceError';
  }
}

export function preferenceErrorMessage(error: unknown): string {
  if (error instanceof PreferenceError || error instanceof APIError) {
    if (error.status === 401) return 'Your session has expired. Sign in again, then try again.';
    if (error.status === 403) return 'Your account cannot edit preferences in this library.';
    if (error.status === 404) return 'This photograph is no longer available for preferences.';
    if (error.status === 409 || error.code === 'preferences_conflict') {
      return 'This photograph changed elsewhere. Reloading its current preferences…';
    }
    if (error.status === 400) return 'Choose a valid favorite or rating.';
  }
  return 'The photo preference request could not be completed. Please try again.';
}

export function isPreferenceConflict(error: unknown): boolean {
  return (error instanceof PreferenceError || error instanceof APIError) &&
    (error.status === 409 || error.code === 'preferences_conflict');
}

export async function getPreferences(
  assetID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  timeoutMS = 10_000
): Promise<PreferenceStatus> {
  const controller = withTimeout(signal, timeoutMS);
  try {
    const response = await fetcher(
      `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/preferences`,
      {
        headers: { Accept: 'application/json' },
        credentials: 'same-origin',
        cache: 'no-store',
        signal: controller.signal
      }
    );
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw preferenceError(response.status, payload);
    if (!isPreferenceStatus(payload, assetID)) {
      throw new PreferenceError(200, 'invalid_preference_status');
    }
    return payload;
  } finally {
    controller.dispose();
  }
}

export async function updatePreferences(
  assetID: string,
  command: PreferenceCommand,
  csrfToken: string,
  options: PreferenceRequestOptions = {}
): Promise<PreferenceStatus> {
  if (!isPreferenceCommand(command)) throw new PreferenceError(400, 'invalid_preference_command');
  const idempotencyKey = options.idempotencyKey ?? createIdempotencyKey();
  if (!isSafeIdempotencyKey(idempotencyKey)) throw new PreferenceError(400, 'invalid_idempotency_key');
  const controller = withTimeout(options.signal, 10_000);
  try {
    const response = await (options.fetcher ?? fetch)(
      `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/preferences/commands`,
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
    if (!response.ok) throw preferenceError(response.status, payload);
    if (!isPreferenceStatus(payload, assetID)) {
      throw new PreferenceError(200, 'invalid_preference_status');
    }
    return payload;
  } finally {
    controller.dispose();
  }
}

export function isPreferenceStatus(value: unknown, expectedAssetID?: string): value is PreferenceStatus {
  if (!hasExactKeys(
    value,
    ['asset_id', 'current_revision_id', 'library_id', 'generation', 'preference_revision_id', 'favorite', 'rating', 'history'],
    ['replayed']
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
    !Array.isArray(value.history) ||
    value.history.length > 50 ||
    !value.history.every(isPreferenceHistoryEntry) ||
    (value.replayed !== undefined && typeof value.replayed !== 'boolean')
  ) return false;
  if (value.generation === 0 && (value.preference_revision_id !== null || value.history.length !== 0 || value.favorite || value.rating !== null)) return false;
  const generation = value.generation;
  if (generation > 0 && value.preference_revision_id === null) return false;
  return value.history.every((entry) => entry.generation <= generation);
}

export function isPreferenceHistoryEntry(value: unknown): value is PreferenceHistoryEntry {
  if (!hasExactKeys(
    value,
    ['preference_revision_id', 'generation', 'operation', 'favorite', 'rating', 'created_at', 'created_by']
  )) return false;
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

export function isPreferenceCommand(value: unknown): value is PreferenceCommand {
  if (!isRecord(value) || !isUUID(value.expected_revision_id) || !isNonnegativeSafeInteger(value.expected_generation)) return false;
  if (value.operation === 'set') {
    return hasExactKeys(value, ['expected_revision_id', 'expected_generation', 'operation', 'favorite', 'rating']) &&
      typeof value.favorite === 'boolean' && isRatingOrNull(value.rating) &&
      (value.favorite || value.rating !== null);
  }
  if (value.operation === 'clear') {
    return hasExactKeys(value, ['expected_revision_id', 'expected_generation', 'operation']);
  }
  return value.operation === 'restore' &&
    hasExactKeys(value, ['expected_revision_id', 'expected_generation', 'operation', 'restore_preference_revision_id']) &&
    isUUID(value.restore_preference_revision_id);
}

export function createIdempotencyKey(): string {
  if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
  throw new Error('Secure idempotency keys are unavailable.');
}

function preferenceError(status: number, payload: unknown): PreferenceError {
  const code = isRecord(payload) && isRecord(payload.error) && typeof payload.error.code === 'string' ? payload.error.code : 'request_failed';
  const message = isRecord(payload) && isRecord(payload.error) && typeof payload.error.message === 'string' ? payload.error.message : undefined;
  return new PreferenceError(status, code, message);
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

function isSafeIdempotencyKey(value: unknown): value is string {
  return typeof value === 'string' && value.length >= 16 && value.length <= 200 && !/[\u0000-\u001f\u007f]/u.test(value);
}

function withTimeout(signal: AbortSignal | undefined, timeoutMS: number) {
  const controller = new AbortController();
  const abort = () => controller.abort();
  signal?.addEventListener('abort', abort, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = globalThis.setTimeout(() => controller.abort(), timeoutMS);
  return { signal: controller.signal, dispose: () => { globalThis.clearTimeout(timeout); signal?.removeEventListener('abort', abort); } };
}

async function readJSON(response: Response): Promise<unknown> {
  try { return await response.json(); } catch { return undefined; }
}
