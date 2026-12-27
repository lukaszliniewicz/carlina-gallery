import { APIError, requestJSON, type Fetcher } from './auth';
import { createIdempotencyKey } from './capture-date-correction';

export type { Fetcher } from './auth';

export type CaptureDateCandidateBackfillRunStatus =
  | 'queued'
  | 'freezing'
  | 'publishing'
  | 'cancelling'
  | 'completed'
  | 'cancelled'
  | 'dead';

export type CaptureDateCandidateBackfillRun = {
  status: CaptureDateCandidateBackfillRunStatus;
  examined: number;
  eligible: number;
  processed: number;
  changed: number;
  stale: number;
  unchanged: number;
  filename_appended: number;
  source_appended: number;
};

export type CaptureDateCandidateBackfillStatus = {
  generation: number;
  cursor_epoch: number;
  run?: CaptureDateCandidateBackfillRun;
  replayed?: boolean;
};

export class CaptureDateCandidateBackfillError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: string,
    message = 'The capture-date candidate backfill request could not be completed.'
  ) {
    super(message);
    this.name = 'CaptureDateCandidateBackfillError';
  }
}

const runStatuses = new Set<CaptureDateCandidateBackfillRunStatus>([
  'queued',
  'freezing',
  'publishing',
  'cancelling',
  'completed',
  'cancelled',
  'dead'
]);

const backendRunStates = new Set([
  'queued',
  'freezing',
  'publishing',
  'cancel_requested',
  'cancelled',
  'completed',
  'dead'
]);

const statusKeys = ['generation', 'cursor_epoch', 'run', 'replayed'] as const;
const runCountKeys = [
  'examined',
  'eligible',
  'processed',
  'changed',
  'stale',
  'unchanged',
  'filename_appended',
  'source_appended'
] as const;

export async function getCaptureDateCandidateBackfillStatus(
  libraryID: string,
  fetcher: Fetcher = fetch
): Promise<CaptureDateCandidateBackfillStatus> {
  try {
    return projectStatus(
      await requestJSON<unknown>(fetcher, captureDateCandidateBackfillPath(libraryID))
    );
  } catch (error) {
    throw candidateBackfillError(error);
  }
}

export async function startCaptureDateCandidateBackfill(
  libraryID: string,
  expectedGeneration: number,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  idempotencyKey = createIdempotencyKey()
): Promise<CaptureDateCandidateBackfillStatus> {
  return mutateCaptureDateCandidateBackfill(
    libraryID,
    'start',
    expectedGeneration,
    csrfToken,
    fetcher,
    idempotencyKey
  );
}

export async function cancelCaptureDateCandidateBackfill(
  libraryID: string,
  expectedGeneration: number,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  idempotencyKey = createIdempotencyKey()
): Promise<CaptureDateCandidateBackfillStatus> {
  return mutateCaptureDateCandidateBackfill(
    libraryID,
    'cancel',
    expectedGeneration,
    csrfToken,
    fetcher,
    idempotencyKey
  );
}

export async function retryCaptureDateCandidateBackfill(
  libraryID: string,
  expectedGeneration: number,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  idempotencyKey = createIdempotencyKey()
): Promise<CaptureDateCandidateBackfillStatus> {
  return mutateCaptureDateCandidateBackfill(
    libraryID,
    'retry',
    expectedGeneration,
    csrfToken,
    fetcher,
    idempotencyKey
  );
}

export function captureDateCandidateBackfillErrorMessage(error: unknown, action = 'load'): string {
  if (!(error instanceof CaptureDateCandidateBackfillError)) {
    return action === 'load'
      ? 'Historical capture-date evidence could not be loaded. Try again shortly.'
      : 'Historical capture-date evidence could not be changed. Try again shortly.';
  }
  if (error.status === 401) return 'Your session expired. Sign in again, then retry.';
  if (error.status === 403 || error.code === 'capture_date_candidate_backfill_forbidden') {
    return 'Only an active owner of this library can repair historical capture-date evidence.';
  }
  if (error.status === 404) return 'This library is no longer available. Reload the account page.';
  if (error.status === 409 || error.code === 'capture_date_candidate_backfill_conflict') {
    return 'This backfill changed elsewhere. The current server state is being reloaded.';
  }
  if (error.status === 503 || error.code === 'capture_date_candidate_backfill_unavailable') {
    return 'Historical capture-date evidence is temporarily unavailable. Try again shortly.';
  }
  if (error.status === 400 || error.code === 'invalid_capture_date_candidate_backfill_input') {
    return 'The server version is no longer current. Reload before trying again.';
  }
  return action === 'load'
    ? 'Historical capture-date evidence could not be loaded. Try again shortly.'
    : 'Historical capture-date evidence could not be changed. Try again shortly.';
}

function captureDateCandidateBackfillPath(libraryID: string): string {
  if (!libraryID.trim()) throw new CaptureDateCandidateBackfillError(400, 'invalid_library');
  return `/api/v1/libraries/${encodeURIComponent(libraryID)}/capture-date-candidate-backfill`;
}

async function mutateCaptureDateCandidateBackfill(
  libraryID: string,
  action: 'start' | 'cancel' | 'retry',
  expectedGeneration: number,
  csrfToken: string,
  fetcher: Fetcher,
  idempotencyKey: string
): Promise<CaptureDateCandidateBackfillStatus> {
  if (!Number.isSafeInteger(expectedGeneration) || expectedGeneration < 0) {
    throw new CaptureDateCandidateBackfillError(400, 'invalid_generation');
  }
  if (!isSafeIdempotencyKey(idempotencyKey)) {
    throw new CaptureDateCandidateBackfillError(400, 'invalid_idempotency_key');
  }
  try {
    return projectStatus(
      await requestJSON<unknown>(fetcher, `${captureDateCandidateBackfillPath(libraryID)}/${action}`, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'X-CSRF-Token': csrfToken,
          'Idempotency-Key': idempotencyKey
        },
        body: JSON.stringify({ expected_generation: expectedGeneration })
      })
    );
  } catch (error) {
    throw candidateBackfillError(error);
  }
}

function candidateBackfillError(error: unknown): CaptureDateCandidateBackfillError {
  if (error instanceof CaptureDateCandidateBackfillError) return error;
  if (error instanceof APIError) return new CaptureDateCandidateBackfillError(error.status, error.code);
  return new CaptureDateCandidateBackfillError(0, 'request_failed');
}

function projectStatus(value: unknown): CaptureDateCandidateBackfillStatus {
  const record = exactRecord(value, 'capture-date candidate backfill status', statusKeys);
  if (!isNonnegativeSafeInteger(record.generation) || !isNonnegativeSafeInteger(record.cursor_epoch)) {
    throw new CaptureDateCandidateBackfillError(200, 'invalid_capture_date_candidate_backfill');
  }
  if (record.run !== undefined && record.run !== null) {
    const run = projectRun(record.run);
    return {
      generation: record.generation,
      cursor_epoch: record.cursor_epoch,
      run,
      ...(record.replayed === undefined ? {} : { replayed: requiredBoolean(record.replayed) })
    };
  }
  if (record.run !== undefined) {
    throw new CaptureDateCandidateBackfillError(200, 'invalid_capture_date_candidate_backfill');
  }
  return {
    generation: record.generation,
    cursor_epoch: record.cursor_epoch,
    ...(record.replayed === undefined ? {} : { replayed: requiredBoolean(record.replayed) })
  };
}

function projectRun(value: unknown): CaptureDateCandidateBackfillRun {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) {
    throw new CaptureDateCandidateBackfillError(200, 'invalid_capture_date_candidate_backfill');
  }
  return projectBackendRun(value as Record<string, unknown>);
}

function projectBackendRun(value: Record<string, unknown>): CaptureDateCandidateBackfillRun {
  const record = exactRecord(value, 'capture-date candidate backfill run', ['state', 'progress']);
  if (typeof record.state !== 'string' || !backendRunStates.has(record.state)) {
    throw new CaptureDateCandidateBackfillError(200, 'invalid_capture_date_candidate_backfill');
  }
  const progress = exactRecord(
    record.progress,
    'capture-date candidate backfill progress',
    ['state', 'examined', 'frozen', 'processed', 'changed', 'stale', 'unchanged', 'filename_appended', 'source_appended']
  );
  if (progress.state !== record.state) {
    throw new CaptureDateCandidateBackfillError(200, 'invalid_capture_date_candidate_backfill');
  }
  // The backend exposes aggregate scan and freeze counters only. During the
  // freeze phase, examined is a lower-bound-so-far and frozen is the eligible
  // subset; the UI never invents a final total or presents per-revision data.
  return projectRunCounts(
    normalizeRunStatus(record.state),
    {
      status: normalizeRunStatus(record.state),
      examined: progress.examined,
      eligible: progress.frozen,
      processed: progress.processed,
      changed: progress.changed,
      stale: progress.stale,
      unchanged: progress.unchanged,
      filename_appended: progress.filename_appended,
      source_appended: progress.source_appended
    }
  );
}

function projectRunCounts(status: CaptureDateCandidateBackfillRunStatus, record: Record<string, unknown>) {
  const counts = runCountKeys.map((key) => [key, record[key]] as const);
  for (const [, valueForKey] of counts) {
    if (!isNonnegativeSafeInteger(valueForKey)) {
      throw new CaptureDateCandidateBackfillError(200, 'invalid_capture_date_candidate_backfill');
    }
  }
  const examined = record.examined as number;
  const eligible = record.eligible as number;
  const processed = record.processed as number;
  const changed = record.changed as number;
  const stale = record.stale as number;
  const unchanged = record.unchanged as number;
  const filenameAppended = record.filename_appended as number;
  const sourceAppended = record.source_appended as number;
  if (
    eligible > examined ||
    processed > eligible ||
    changed > processed ||
    stale > processed ||
    unchanged > processed ||
    changed + stale + unchanged !== processed ||
    filenameAppended > changed ||
    sourceAppended > changed
  ) {
    throw new CaptureDateCandidateBackfillError(200, 'invalid_capture_date_candidate_backfill');
  }
  return {
    status,
    examined,
    eligible,
    processed,
    changed,
    stale,
    unchanged,
    filename_appended: filenameAppended,
    source_appended: sourceAppended
  };
}

function normalizeRunStatus(value: string): CaptureDateCandidateBackfillRunStatus {
  if (value === 'cancel_requested') return 'cancelling';
  if (!runStatuses.has(value as CaptureDateCandidateBackfillRunStatus)) {
    throw new CaptureDateCandidateBackfillError(200, 'invalid_capture_date_candidate_backfill');
  }
  return value as CaptureDateCandidateBackfillRunStatus;
}

function exactRecord(
  value: unknown,
  name: string,
  keys: readonly string[]
): Record<string, unknown> {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) {
    throw new CaptureDateCandidateBackfillError(200, 'invalid_capture_date_candidate_backfill');
  }
  const record = value as Record<string, unknown>;
  if (Object.keys(record).some((key) => !keys.includes(key))) {
    throw new CaptureDateCandidateBackfillError(200, 'invalid_capture_date_candidate_backfill');
  }
  return record;
}

function requiredBoolean(value: unknown): boolean {
  if (typeof value !== 'boolean') {
    throw new CaptureDateCandidateBackfillError(200, 'invalid_capture_date_candidate_backfill');
  }
  return value;
}

function isNonnegativeSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function isSafeIdempotencyKey(value: unknown): value is string {
  return typeof value === 'string' && /^[A-Za-z0-9][A-Za-z0-9._:-]{7,127}$/.test(value);
}
