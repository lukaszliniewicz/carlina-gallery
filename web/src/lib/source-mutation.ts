import { APIError, type Fetcher } from './auth';

/** Browser-safe lifecycle projection for one logical asset. */
export type SourceMutationLifecycleState = 'active' | 'trash_pending' | 'trashed' | 'restore_pending';
export type SourceMutationOperation = 'trash' | 'restore';

export type SourceMutationHistoryEntry = {
  lifecycle_event_id: string;
  mutation_id: string;
  operation: SourceMutationOperation;
  transition: string;
  state: SourceMutationLifecycleState;
  created_at: string;
  created_by: string;
  failure_code?: string | null;
};

export type SourceMutationActive = {
  mutation_id: string;
  operation: SourceMutationOperation;
  execution_generation: number;
  created_at: string;
};

export type SourceMutationStatus = {
  asset_id: string;
  current_revision_id: string;
  library_id: string;
  generation: number;
  lifecycle_state: SourceMutationLifecycleState;
  editable: boolean;
  allowed_operations: SourceMutationOperation[];
  active_mutation?: SourceMutationActive | null;
  history: SourceMutationHistoryEntry[];
  replayed?: boolean;
};

export type SourceMutationCommand = {
  expected_revision_id: string;
  expected_generation: number;
  operation: SourceMutationOperation;
};

export type SourceMutationRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  idempotencyKey?: string;
};

export class SourceMutationError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: string,
    message = 'The photo status could not be updated.'
  ) {
    super(message);
    this.name = 'SourceMutationError';
  }
}

export function sourceMutationErrorMessage(error: unknown): string {
  if (error instanceof SourceMutationError || error instanceof APIError) {
    if (error.status === 401) return 'Your session has expired. Sign in again, then try again.';
    if (error.status === 403) return 'Your account cannot change this photo’s status.';
    if (error.status === 404) return 'This photo is no longer available.';
    if (error.status === 409 || error.code === 'source_mutation_conflict') {
      return 'This photo changed elsewhere. Reload its current status before trying again.';
    }
    if (error.status === 400) return 'That photo status change is not valid right now.';
  }
  return 'The photo status could not be updated. Please try again.';
}

export function isSourceMutationConflict(error: unknown): boolean {
  return (error instanceof SourceMutationError || error instanceof APIError) &&
    (error.status === 409 || error.code === 'source_mutation_conflict');
}

export async function getSourceMutationStatus(
  assetID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  timeoutMS = 10_000
): Promise<SourceMutationStatus> {
  const controller = withTimeout(signal, timeoutMS);
  try {
    const response = await fetcher(
      `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/source-mutation`,
      {
        headers: { Accept: 'application/json' },
        credentials: 'same-origin',
        cache: 'no-store',
        signal: controller.signal
      }
    );
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw sourceMutationError(response.status, payload);
    if (!isSourceMutationStatus(payload, assetID)) {
      throw new SourceMutationError(200, 'invalid_source_mutation_status');
    }
    return payload;
  } finally {
    controller.dispose();
  }
}

export async function updateSourceMutation(
  assetID: string,
  command: SourceMutationCommand,
  csrfToken: string,
  options: SourceMutationRequestOptions = {}
): Promise<SourceMutationStatus> {
  if (!isSourceMutationCommand(command)) throw new SourceMutationError(400, 'invalid_source_mutation_command');
  const idempotencyKey = options.idempotencyKey ?? createIdempotencyKey();
  if (!isSafeIdempotencyKey(idempotencyKey)) throw new SourceMutationError(400, 'invalid_idempotency_key');
  const controller = withTimeout(options.signal, 10_000);
  try {
    const response = await (options.fetcher ?? fetch)(
      `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/source-mutation/commands`,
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
    if (!response.ok) throw sourceMutationError(response.status, payload);
    if (!isSourceMutationStatus(payload, assetID)) {
      throw new SourceMutationError(200, 'invalid_source_mutation_status');
    }
    return payload;
  } finally {
    controller.dispose();
  }
}

export function isSourceMutationStatus(value: unknown, expectedAssetID?: string): value is SourceMutationStatus {
  if (!hasExactKeys(
    value,
    ['asset_id', 'current_revision_id', 'library_id', 'generation', 'lifecycle_state', 'editable', 'allowed_operations', 'history'],
    ['active_mutation', 'replayed']
  )) return false;
  if (
    !isUUID(value.asset_id) ||
    (expectedAssetID !== undefined && value.asset_id !== expectedAssetID) ||
    !isUUID(value.current_revision_id) ||
    !isUUID(value.library_id) ||
    !isNonnegativeSafeInteger(value.generation) ||
    !isLifecycleState(value.lifecycle_state) ||
    typeof value.editable !== 'boolean' ||
    !Array.isArray(value.allowed_operations) ||
    !value.allowed_operations.every(isOperation) ||
    new Set(value.allowed_operations).size !== value.allowed_operations.length ||
    !Array.isArray(value.history) ||
    value.history.length > 50 ||
    !value.history.every(isSourceMutationHistoryEntry) ||
    (value.active_mutation !== undefined && value.active_mutation !== null && !isSourceMutationActive(value.active_mutation)) ||
    (value.replayed !== undefined && typeof value.replayed !== 'boolean')
  ) return false;
  if (value.lifecycle_state === 'active' && value.active_mutation != null) return false;
  if (value.lifecycle_state === 'trashed' && value.active_mutation != null) return false;
  if (value.active_mutation != null && value.active_mutation.execution_generation !== value.generation) return false;
  return true;
}

export function isSourceMutationHistoryEntry(value: unknown): value is SourceMutationHistoryEntry {
  if (!hasExactKeys(
    value,
    ['lifecycle_event_id', 'mutation_id', 'operation', 'transition', 'state', 'created_at', 'created_by'],
    ['failure_code']
  )) return false;
  return isUUID(value.lifecycle_event_id) && isUUID(value.mutation_id) &&
    isOperation(value.operation) &&
    isSafeCode(value.transition) &&
    isLifecycleState(value.state) &&
    isRFC3339Instant(value.created_at) &&
    isSafeActorText(value.created_by) &&
    (value.failure_code === undefined || value.failure_code === null || isSourceMutationFailureCode(value.failure_code));
}

/** Failure classes are a closed, browser-safe vocabulary; never pass through
 * provider messages, paths, keys, or worker diagnostics. */
export function isSourceMutationFailureCode(value: unknown): value is NonNullable<SourceMutationHistoryEntry['failure_code']> {
  return typeof value === 'string' && failureCodes.includes(value);
}

const failureCodes = [
  'source.authority_lost', 'source.execution_failed', 'source.cancelled',
  'source.refused', 'source.busy', 'source.outcome_unknown'
];

/** Says what happened to a photo whose move to the trash or back has failed, and why if that is known. */
export function sourceMutationFailureText(operation: 'trash' | 'restore', code?: string | null): string {
  if (code === 'source.outcome_unknown') {
    return operation === 'trash'
      ? 'The photo was not moved to the trash. Its file was not where the gallery expected it, so the photo appears again once the next scan has found it.'
      : 'The photo is still in the trash of the gallery, but Nextcloud no longer has its file there. If the file turns up in a folder, the photo comes back by itself.';
  }
  const outcome = operation === 'trash'
    ? 'The photo was not moved to the trash and stays where it was.'
    : 'The photo was not restored and stays in the trash.';
  if (code === 'source.refused') return `${outcome} Nextcloud refused the request. The file may have changed, or you may not have the permission.`;
  if (code === 'source.busy') return `${outcome} The file was in use in Nextcloud. Try again in a few minutes.`;
  if (code === 'source.authority_lost') return `${outcome} The gallery no longer has access to its folder.`;
  return outcome;
}

export function isSourceMutationActive(value: unknown): value is SourceMutationActive {
  if (!hasExactKeys(value, ['mutation_id', 'operation', 'execution_generation', 'created_at'])) return false;
  return isUUID(value.mutation_id) && isPositiveSafeInteger(value.execution_generation) &&
    isOperation(value.operation) &&
    isRFC3339Instant(value.created_at);
}

export function isSourceMutationCommand(value: unknown): value is SourceMutationCommand {
  return isRecord(value) &&
    hasExactKeys(value, ['expected_revision_id', 'expected_generation', 'operation']) &&
    isUUID(value.expected_revision_id) &&
    isNonnegativeSafeInteger(value.expected_generation) &&
    isOperation(value.operation);
}

function sourceMutationError(status: number, payload: unknown): SourceMutationError {
  const code = isRecord(payload) && isRecord(payload.error) && typeof payload.error.code === 'string'
    ? payload.error.code
    : 'request_failed';
  return new SourceMutationError(status, code);
}

function createIdempotencyKey(): string {
  if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
  throw new SourceMutationError(400, 'invalid_idempotency_key');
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

function isLifecycleState(value: unknown): value is SourceMutationLifecycleState {
  return value === 'active' || value === 'trash_pending' || value === 'trashed' || value === 'restore_pending';
}

function isOperation(value: unknown): value is SourceMutationOperation {
  return value === 'trash' || value === 'restore';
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

function isSafeCode(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 100 && /^[a-z][a-z0-9_]*$/.test(value);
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
