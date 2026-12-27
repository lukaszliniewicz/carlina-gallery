import { type Fetcher, APIError } from './auth';

export const MAX_SOURCE_MUTATION_BATCH_ITEMS = 100;

export type SourceMutationBatchItemInput = {
  asset_id: string;
  expected_revision_id: string;
};

export type SourceMutationBatchState = 'queued' | 'completed' | 'cancelled' | 'dead';
export type SourceMutationBatchItemState = 'queued' | 'issued' | 'failed' | 'cancelled';
export type SourceMutationBatchOperation = 'cancel' | 'retry';

export type SourceMutationBatchItemStatus = {
  ordinal: number;
  state: SourceMutationBatchItemState;
  code?: SourceMutationBatchFailureCode;
};

export type SourceMutationBatchFailureCode =
  | 'unavailable'
  | 'authority_lost'
  | 'cancelled'
  | 'driver_failed';

export type SourceMutationBatchStatus = {
  batch_id: string;
  state: SourceMutationBatchState;
  generation: number;
  total: number;
  queued: number;
  issued: number;
  failed: number;
  cancelled: number;
  items?: SourceMutationBatchItemStatus[];
  replayed?: boolean;
};

export type SourceMutationBatchRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  idempotencyKey?: string;
};

export class SourceMutationBatchError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: string,
    message = 'The selected photographs could not be moved to Trash.'
  ) {
    super(message);
    this.name = 'SourceMutationBatchError';
  }
}

export function sourceMutationBatchErrorMessage(error: unknown): string {
  if (error instanceof SourceMutationBatchError || error instanceof APIError) {
    if (error.status === 401) return 'Your session has expired. Sign in again, then try again.';
    if (error.status === 403) return 'Your account cannot move these photographs to Trash.';
    if (error.status === 404) return 'This batch is no longer available. Reload the Timeline and try again.';
    if (error.status === 409) return 'This batch changed elsewhere. Reload its current status before trying again.';
    if (error.status === 400) return 'That Trash batch is not valid right now.';
  }
  return 'The selected photographs could not be moved to Trash. Please try again.';
}

export async function startSourceMutationBatch(
  items: SourceMutationBatchItemInput[],
  csrfToken: string,
  options: SourceMutationBatchRequestOptions = {}
): Promise<SourceMutationBatchStatus> {
  if (!isBatchItems(items)) throw new SourceMutationBatchError(400, 'invalid_batch_items');
  const idempotencyKey = options.idempotencyKey ?? createSourceMutationBatchIdempotencyKey();
  if (!isSafeIdempotencyKey(idempotencyKey)) throw new SourceMutationBatchError(400, 'invalid_idempotency_key');
  return requestBatch(
    '/api/v1/gallery/source-mutation/batches',
    {
      method: 'POST',
      headers: batchHeaders(csrfToken, idempotencyKey),
      body: JSON.stringify({ items })
    },
    options
  );
}

export async function getSourceMutationBatch(
  batchID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<SourceMutationBatchStatus> {
  if (!isUUID(batchID)) throw new SourceMutationBatchError(400, 'invalid_batch_id');
  return requestBatch(
    `/api/v1/gallery/source-mutation/batches/${encodeURIComponent(batchID)}`,
    { headers: { Accept: 'application/json' } },
    { fetcher, signal }
  );
}

export async function commandSourceMutationBatch(
  batchID: string,
  operation: SourceMutationBatchOperation,
  expectedGeneration: number,
  csrfToken: string,
  options: SourceMutationBatchRequestOptions = {}
): Promise<SourceMutationBatchStatus> {
  if (!isUUID(batchID) || !isPositiveSafeInteger(expectedGeneration) || !isBatchOperation(operation)) {
    throw new SourceMutationBatchError(400, 'invalid_batch_command');
  }
  const idempotencyKey = options.idempotencyKey ?? createSourceMutationBatchIdempotencyKey();
  if (!isSafeIdempotencyKey(idempotencyKey)) throw new SourceMutationBatchError(400, 'invalid_idempotency_key');
  return requestBatch(
    `/api/v1/gallery/source-mutation/batches/${encodeURIComponent(batchID)}/commands`,
    {
      method: 'POST',
      headers: batchHeaders(csrfToken, idempotencyKey),
      body: JSON.stringify({ operation, expected_generation: expectedGeneration })
    },
    options
  );
}

export function isSourceMutationBatchStatus(value: unknown): value is SourceMutationBatchStatus {
  if (!hasExactKeys(
    value,
    ['batch_id', 'state', 'generation', 'total', 'queued', 'issued', 'failed', 'cancelled'],
    ['items', 'replayed']
  )) return false;
  if (!isUUID(value.batch_id) || !isBatchState(value.state) ||
    !isPositiveSafeInteger(value.generation) || !isBatchCount(value.total) ||
    !isBatchCount(value.queued) || !isBatchCount(value.issued) ||
    !isBatchCount(value.failed) || !isBatchCount(value.cancelled)) return false;
  const total = value.total as number;
  if ((value.queued as number) + (value.issued as number) + (value.failed as number) + (value.cancelled as number) !== total) return false;
  if (value.items !== undefined && (
    !Array.isArray(value.items) || value.items.length > total ||
    !value.items.every(isSourceMutationBatchItemStatus)
  )) return false;
  if (value.items !== undefined) {
    const ordinals = new Set(value.items.map((item) => item.ordinal));
    if (ordinals.size !== value.items.length || [...ordinals].some((ordinal) => ordinal > total)) return false;
  }
  return value.replayed === undefined || typeof value.replayed === 'boolean';
}

export function isSourceMutationBatchItemStatus(value: unknown): value is SourceMutationBatchItemStatus {
  if (!hasExactKeys(value, ['ordinal', 'state'], ['code'])) return false;
  return isPositiveSafeInteger(value.ordinal) && isBatchItemState(value.state) &&
    (value.code === undefined || isBatchFailureCode(value.code));
}

export function isBatchItems(value: unknown): value is SourceMutationBatchItemInput[] {
  if (!Array.isArray(value) || value.length < 1 || value.length > MAX_SOURCE_MUTATION_BATCH_ITEMS) return false;
  const assets = new Set<string>();
  return value.every((item) => {
    if (!hasExactKeys(item, ['asset_id', 'expected_revision_id']) || !isUUID(item.asset_id) || !isUUID(item.expected_revision_id)) return false;
    if (assets.has(item.asset_id)) return false;
    assets.add(item.asset_id);
    return true;
  });
}

function batchHeaders(csrfToken: string, idempotencyKey: string) {
  return {
    Accept: 'application/json',
    'Content-Type': 'application/json',
    'X-CSRF-Token': csrfToken,
    'Idempotency-Key': idempotencyKey
  };
}

async function requestBatch(
  input: string,
  init: RequestInit,
  options: SourceMutationBatchRequestOptions
): Promise<SourceMutationBatchStatus> {
  const controller = withTimeout(options.signal, 10_000);
  try {
    const response = await (options.fetcher ?? fetch)(input, {
      ...init,
      credentials: 'same-origin',
      cache: 'no-store',
      signal: controller.signal
    });
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw batchError(response.status, payload);
    if (!isSourceMutationBatchStatus(payload)) throw new SourceMutationBatchError(200, 'invalid_batch_status');
    return payload;
  } finally {
    controller.dispose();
  }
}

function batchError(status: number, payload: unknown): SourceMutationBatchError {
  const code = isRecord(payload) && isRecord(payload.error) && typeof payload.error.code === 'string' && isSafeCode(payload.error.code)
    ? payload.error.code
    : 'request_failed';
  return new SourceMutationBatchError(status, code);
}

async function readJSON(response: Response): Promise<unknown> {
  try {
    return await response.json();
  } catch {
    return null;
  }
}

export function createSourceMutationBatchIdempotencyKey(): string {
  if (globalThis.crypto?.randomUUID) return `source-mutation-batch.${globalThis.crypto.randomUUID()}`;
  throw new SourceMutationBatchError(400, 'invalid_idempotency_key');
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

function hasExactKeys(value: unknown, required: string[], optional: string[] = []): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const keys = Object.keys(value);
  return required.every((key) => Object.hasOwn(value, key)) && keys.every((key) => required.includes(key) || optional.includes(key));
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(value);
}

function isPositiveSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

function isBatchCount(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0 && value <= MAX_SOURCE_MUTATION_BATCH_ITEMS;
}

function isBatchState(value: unknown): value is SourceMutationBatchState {
  return value === 'queued' || value === 'completed' || value === 'cancelled' || value === 'dead';
}

function isBatchItemState(value: unknown): value is SourceMutationBatchItemState {
  return value === 'queued' || value === 'issued' || value === 'failed' || value === 'cancelled';
}

function isBatchOperation(value: unknown): value is SourceMutationBatchOperation {
  return value === 'cancel' || value === 'retry';
}

function isBatchFailureCode(value: unknown): value is SourceMutationBatchFailureCode {
  return value === 'unavailable' || value === 'authority_lost' || value === 'cancelled' || value === 'driver_failed';
}

function isSafeCode(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 100 && /^[a-z][a-z0-9_.-]*$/.test(value);
}

function isSafeIdempotencyKey(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 200 && value.trim() === value;
}
