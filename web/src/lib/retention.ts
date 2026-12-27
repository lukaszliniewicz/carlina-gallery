import type { Fetcher } from './auth';

/** The only retention states admitted by the browser projection. */
export type RetentionState = 'restorable' | 'held' | 'retention_eligible' | 'external_retention';

/** This is a fixed policy fact, not an item deadline or a deletion promise. */
export const MANAGED_ELIGIBILITY_AFTER_DAYS = 30;

export type RetentionPolicyStatus = {
  enabled: boolean;
  generation: number;
  managed_eligibility_after_days: number;
};

export type RetentionHoldStatus = {
  retention_state: RetentionState;
  held: boolean;
  generation: number;
};

export type RetentionHoldOperation = 'apply' | 'release';

export class RetentionError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: RetentionErrorCode,
    message = 'The retention status could not be loaded.'
  ) {
    super(message);
    this.name = 'RetentionError';
  }
}

export type RetentionErrorCode =
  | 'request_failed'
  | 'invalid_retention_policy'
  | 'invalid_retention_hold'
  | 'retention_policy_unavailable'
  | 'retention_policy_not_found'
  | 'retention_policy_forbidden'
  | 'retention_policy_conflict'
  | 'retention_hold_not_found'
  | 'retention_hold_conflict';

export function retentionErrorMessage(error: unknown): string {
  if (!(error instanceof RetentionError)) return 'The retention status could not be loaded. Please try again.';
  if (error.status === 401) return 'Your session has expired. Sign in again, then try again.';
  if (error.status === 403) return 'Your account cannot change this retention setting.';
  if (error.status === 404) return 'This retention setting is not available.';
  if (error.status === 409 || error.code === 'retention_policy_conflict' || error.code === 'retention_hold_conflict') {
    return 'This retention setting changed elsewhere. Reload it before trying again.';
  }
  if (error.status === 503 || error.code === 'retention_policy_unavailable') {
    return 'Retention settings are temporarily unavailable. Please try again shortly.';
  }
  return 'The retention setting could not be updated. Please try again.';
}

export function isRetentionConflict(error: unknown): boolean {
  return error instanceof RetentionError &&
    (error.status === 409 || error.code === 'retention_policy_conflict' || error.code === 'retention_hold_conflict');
}

export async function getRetentionPolicy(
  libraryID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<RetentionPolicyStatus> {
  assertUUID(libraryID);
  return requestRetention<RetentionPolicyStatus>(
    `/api/v1/libraries/${encodeURIComponent(libraryID)}/retention-policy`,
    fetcher,
    signal,
    undefined,
    isRetentionPolicyStatus,
    'invalid_retention_policy'
  );
}

export async function setRetentionPolicy(
  libraryID: string,
  expectedGeneration: number,
  enabled: boolean,
  csrfToken: string,
  options: RetentionRequestOptions = {}
): Promise<RetentionPolicyStatus> {
  assertUUID(libraryID);
  if (!isNonnegativeSafeInteger(expectedGeneration) || typeof enabled !== 'boolean') {
    throw new RetentionError(400, 'invalid_retention_policy');
  }
  return requestRetention<RetentionPolicyStatus>(
    `/api/v1/libraries/${encodeURIComponent(libraryID)}/retention-policy`,
    options.fetcher ?? fetch,
    options.signal,
    {
      method: 'POST',
      headers: mutationHeaders(csrfToken, options.idempotencyKey),
      body: JSON.stringify({ expected_generation: expectedGeneration, enabled })
    },
    isRetentionPolicyStatus,
    'invalid_retention_policy'
  );
}

export async function getRetentionHold(
  assetID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<RetentionHoldStatus> {
  assertUUID(assetID);
  return requestRetention<RetentionHoldStatus>(
    `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/retention-hold`,
    fetcher,
    signal,
    undefined,
    isRetentionHoldStatus,
    'invalid_retention_hold'
  );
}

export async function setRetentionHold(
  assetID: string,
  expectedRevisionID: string,
  expectedGeneration: number,
  operation: RetentionHoldOperation,
  csrfToken: string,
  options: RetentionRequestOptions = {}
): Promise<RetentionHoldStatus> {
  assertUUID(assetID);
  if (!isUUID(expectedRevisionID) || !isNonnegativeSafeInteger(expectedGeneration) ||
      (operation !== 'apply' && operation !== 'release')) {
    throw new RetentionError(400, 'invalid_retention_hold');
  }
  const body: Record<string, unknown> = {
    expected_revision_id: expectedRevisionID,
    expected_generation: expectedGeneration,
    operation
  };
  if (operation === 'release') body.closed_reason_category = 'administrative';
  return requestRetention<RetentionHoldStatus>(
    `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/retention-hold`,
    options.fetcher ?? fetch,
    options.signal,
    {
      method: 'POST',
      headers: mutationHeaders(csrfToken, options.idempotencyKey),
      body: JSON.stringify(body)
    },
    isRetentionHoldStatus,
    'invalid_retention_hold'
  );
}

export type RetentionRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  idempotencyKey?: string;
};

export function isRetentionPolicyStatus(value: unknown): value is RetentionPolicyStatus {
  return hasExactKeys(value, ['enabled', 'generation', 'managed_eligibility_after_days']) &&
    typeof value.enabled === 'boolean' &&
    isNonnegativeSafeInteger(value.generation) &&
    value.managed_eligibility_after_days === MANAGED_ELIGIBILITY_AFTER_DAYS;
}

export function isRetentionHoldStatus(value: unknown): value is RetentionHoldStatus {
  return hasExactKeys(value, ['retention_state', 'held', 'generation']) &&
    isRetentionState(value.retention_state) &&
    typeof value.held === 'boolean' &&
    isNonnegativeSafeInteger(value.generation);
}

export function isRetentionState(value: unknown): value is RetentionState {
  return value === 'restorable' || value === 'held' || value === 'retention_eligible' || value === 'external_retention';
}

export function retentionStateLabel(state: RetentionState): string {
  if (state === 'restorable') return 'Restorable';
  if (state === 'held') return 'Held';
  if (state === 'retention_eligible') return 'Eligible for a separately confirmed purge request';
  return 'External retention';
}

async function requestRetention<T>(
  path: string,
  fetcher: Fetcher,
  signal: AbortSignal | undefined,
  init: RequestInit | undefined,
  validator: (value: unknown) => value is T,
  invalidCode: RetentionErrorCode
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
    if (!response.ok) throw retentionError(response.status, payload);
    if (!validator(payload)) throw new RetentionError(200, invalidCode);
    return payload;
  } finally {
    controller.dispose();
  }
}

function mutationHeaders(csrfToken: string, suppliedKey?: string): HeadersInit {
  const idempotencyKey = suppliedKey ?? createIdempotencyKey();
  if (!isSafeIdempotencyKey(idempotencyKey)) throw new RetentionError(400, 'request_failed');
  return {
    Accept: 'application/json',
    'Content-Type': 'application/json',
    'X-CSRF-Token': csrfToken,
    'Idempotency-Key': idempotencyKey
  };
}

function retentionError(status: number, payload: unknown): RetentionError {
  const rawCode = isRecord(payload) && isRecord(payload.error) && typeof payload.error.code === 'string'
    ? payload.error.code
    : '';
  return new RetentionError(status, isRetentionErrorCode(rawCode) ? rawCode : 'request_failed');
}

function isRetentionErrorCode(value: string): value is RetentionErrorCode {
  return value === 'invalid_retention_policy' || value === 'invalid_retention_hold' ||
    value === 'retention_policy_unavailable' || value === 'retention_policy_not_found' ||
    value === 'retention_policy_forbidden' || value === 'retention_policy_conflict' ||
    value === 'retention_hold_not_found' || value === 'retention_hold_conflict';
}

function assertUUID(value: string) {
  if (!isUUID(value) || value !== value.toLowerCase()) throw new RetentionError(400, 'request_failed');
}

function createIdempotencyKey(): string {
  if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
  throw new RetentionError(400, 'request_failed');
}

function isSafeIdempotencyKey(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 512 && !/[\u0000-\u001f\u007f]/.test(value);
}

function hasExactKeys(value: unknown, required: string[]): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const keys = Object.keys(value);
  return keys.length === required.length && required.every((key) => Object.hasOwn(value, key));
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
