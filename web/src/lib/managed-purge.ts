import type { Fetcher } from './auth';

export const MANAGED_PURGE_POLL_INTERVAL_MS = 1500;

export function scheduleManagedPurgePoll(callback: () => void): ReturnType<typeof globalThis.setTimeout> {
  return globalThis.setTimeout(callback, MANAGED_PURGE_POLL_INTERVAL_MS);
}

export type ManagedPurgeState = 'pending' | 'completed' | 'reconcile_required' | 'rolled_back';
export type ManagedPurgeFailureCode = 'authority_lost' | 'plan_blocked' | 'store_ambiguous' | 'store_unavailable' | 'lease_recovered';

export type ManagedPurgeConfirmationInput = {
  expected_revision_id: string;
  expected_lifecycle_generation: number;
  expected_policy_generation: number;
  expected_hold_generation: number;
};

export type ManagedPurgeConfirmation = {
  confirmation_token: string;
  expires_at: string;
};

export type ManagedPurgeStatus = {
  asset_id: string;
  current_revision_id: string;
  library_id: string;
  lifecycle_generation: number;
  state: ManagedPurgeState;
  failure_code?: ManagedPurgeFailureCode;
  replayed?: boolean;
};

export class ManagedPurgeError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: ManagedPurgeErrorCode,
    message = 'The permanent deletion request could not be completed.'
  ) {
    super(message);
    this.name = 'ManagedPurgeError';
  }
}

export type ManagedPurgeErrorCode =
  | 'request_failed'
  | 'invalid_managed_purge_confirmation'
  | 'invalid_managed_purge_status'
  | 'managed_purge_unavailable'
  | 'managed_purge_not_found'
  | 'managed_purge_forbidden'
  | 'managed_purge_conflict';

export type ManagedPurgeRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  idempotencyKey?: string;
};

export async function createManagedPurgeConfirmation(
  assetID: string,
  input: ManagedPurgeConfirmationInput,
  csrfToken: string,
  options: ManagedPurgeRequestOptions = {}
): Promise<ManagedPurgeConfirmation> {
  assertUUID(assetID);
  if (!isManagedPurgeConfirmationInput(input)) throw new ManagedPurgeError(400, 'invalid_managed_purge_confirmation');
  return requestManagedPurge<ManagedPurgeConfirmation>(
    `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/managed-purge/confirmations`,
    options.fetcher ?? fetch,
    options.signal,
    {
      method: 'POST',
      headers: mutationHeaders(csrfToken, options.idempotencyKey),
      body: JSON.stringify(input)
    },
    isManagedPurgeConfirmation,
    'invalid_managed_purge_confirmation'
  );
}

export async function executeManagedPurge(
  assetID: string,
  confirmationToken: string,
  csrfToken: string,
  options: ManagedPurgeRequestOptions = {}
): Promise<ManagedPurgeStatus> {
  assertUUID(assetID);
  if (!isManagedPurgeConfirmationToken(confirmationToken)) throw new ManagedPurgeError(400, 'invalid_managed_purge_confirmation');
  return requestManagedPurge<ManagedPurgeStatus>(
    `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/managed-purge/commands`,
    options.fetcher ?? fetch,
    options.signal,
    {
      method: 'POST',
      headers: mutationHeaders(csrfToken, options.idempotencyKey),
      body: JSON.stringify({ confirmation_token: confirmationToken, acknowledgement: 'PURGE' })
    },
    (value): value is ManagedPurgeStatus => isManagedPurgeStatus(value, assetID),
    'invalid_managed_purge_status'
  );
}

export async function getManagedPurgeStatus(
  assetID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<ManagedPurgeStatus> {
  assertUUID(assetID);
  return requestManagedPurge<ManagedPurgeStatus>(
    `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/managed-purge`,
    fetcher,
    signal,
    undefined,
    (value): value is ManagedPurgeStatus => isManagedPurgeStatus(value, assetID),
    'invalid_managed_purge_status'
  );
}

export function isManagedPurgeConfirmation(value: unknown): value is ManagedPurgeConfirmation {
  return hasExactKeys(value, ['confirmation_token', 'expires_at']) &&
    isManagedPurgeConfirmationToken(value.confirmation_token) && isRFC3339Instant(value.expires_at);
}

export function isManagedPurgeConfirmationToken(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 4096 && !/[\u0000-\u001f\u007f]/.test(value);
}

export function isManagedPurgeIdempotencyKey(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 512 && !/[\u0000-\u001f\u007f]/.test(value);
}

export function createManagedPurgeIdempotencyKey(): string {
  if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
  throw new ManagedPurgeError(400, 'request_failed');
}

export function isManagedPurgeConfirmationInput(value: unknown): value is ManagedPurgeConfirmationInput {
  return hasExactKeys(value, [
    'expected_revision_id',
    'expected_lifecycle_generation',
    'expected_policy_generation',
    'expected_hold_generation'
  ]) && isUUID(value.expected_revision_id) &&
    isNonnegativeSafeInteger(value.expected_lifecycle_generation) &&
    isNonnegativeSafeInteger(value.expected_policy_generation) &&
    isNonnegativeSafeInteger(value.expected_hold_generation);
}

export function isManagedPurgeStatus(value: unknown, expectedAssetID?: string): value is ManagedPurgeStatus {
  if (!hasExactKeys(value, ['asset_id', 'current_revision_id', 'library_id', 'lifecycle_generation', 'state'], ['failure_code', 'replayed'])) return false;
  return isUUID(value.asset_id) && (expectedAssetID === undefined || value.asset_id === expectedAssetID) &&
    isUUID(value.current_revision_id) && isUUID(value.library_id) &&
    isNonnegativeSafeInteger(value.lifecycle_generation) && isManagedPurgeState(value.state) &&
    (value.failure_code === undefined || isManagedPurgeFailureCode(value.failure_code)) &&
    (value.replayed === undefined || typeof value.replayed === 'boolean');
}

export function isManagedPurgeState(value: unknown): value is ManagedPurgeState {
  return value === 'pending' || value === 'completed' || value === 'reconcile_required' || value === 'rolled_back';
}

export function isManagedPurgeFailureCode(value: unknown): value is ManagedPurgeFailureCode {
  return value === 'authority_lost' || value === 'plan_blocked' || value === 'store_ambiguous' ||
    value === 'store_unavailable' || value === 'lease_recovered';
}

export function managedPurgeErrorMessage(error: unknown): string {
  if (!(error instanceof ManagedPurgeError)) return 'The permanent deletion request could not be completed. Please try again.';
  if (error.status === 401) return 'Your session has expired. Sign in again, then try again.';
  if (error.status === 403) return 'Your account cannot permanently delete this item.';
  if (error.status === 404) return 'This permanent deletion request is no longer available.';
  if (error.status === 409 || error.code === 'managed_purge_conflict') {
    return 'This item changed elsewhere. Reload its current status before trying again.';
  }
  if (error.status === 503 || error.code === 'managed_purge_unavailable') {
    return 'Permanent deletion is temporarily unavailable. Please try again shortly.';
  }
  return 'The permanent deletion request could not be completed. Please try again.';
}


async function requestManagedPurge<T>(
  path: string,
  fetcher: Fetcher,
  signal: AbortSignal | undefined,
  init: RequestInit | undefined,
  validator: (value: unknown) => value is T,
  invalidCode: ManagedPurgeErrorCode
): Promise<T> {
  const controller = withTimeout(signal, 10_000);
  try {
    const response = await fetcher(path, {
      ...init,
      headers: init?.headers ?? { Accept: 'application/json' },
      credentials: 'same-origin',
      cache: 'no-store',
      signal: controller.signal
    });
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw managedPurgeError(response.status, payload);
    if (!validator(payload)) throw new ManagedPurgeError(200, invalidCode);
    return payload;
  } finally {
    controller.dispose();
  }
}

function mutationHeaders(csrfToken: string, suppliedKey?: string): HeadersInit {
  const idempotencyKey = suppliedKey ?? createManagedPurgeIdempotencyKey();
  if (!isManagedPurgeIdempotencyKey(idempotencyKey)) throw new ManagedPurgeError(400, 'request_failed');
  return {
    Accept: 'application/json',
    'Content-Type': 'application/json',
    'X-CSRF-Token': csrfToken,
    'Idempotency-Key': idempotencyKey
  };
}

function managedPurgeError(status: number, payload: unknown): ManagedPurgeError {
  const rawCode = isRecord(payload) && isRecord(payload.error) && typeof payload.error.code === 'string'
    ? payload.error.code
    : '';
  return new ManagedPurgeError(status, isManagedPurgeErrorCode(rawCode) ? rawCode : 'request_failed');
}

function isManagedPurgeErrorCode(value: string): value is ManagedPurgeErrorCode {
  return value === 'invalid_managed_purge_confirmation' || value === 'invalid_managed_purge_status' ||
    value === 'managed_purge_unavailable' || value === 'managed_purge_not_found' ||
    value === 'managed_purge_forbidden' || value === 'managed_purge_conflict';
}

function assertUUID(value: string) {
  if (!isUUID(value) || value !== value.toLowerCase()) throw new ManagedPurgeError(400, 'request_failed');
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

function isNonnegativeSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function isRFC3339Instant(value: unknown): value is string {
  return typeof value === 'string' && value.length <= 40 &&
    /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(value) &&
    Number.isFinite(Date.parse(value));
}

async function readJSON(response: Response): Promise<unknown> {
  try { return await response.json(); } catch { return undefined; }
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
