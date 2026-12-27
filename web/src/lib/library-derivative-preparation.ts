import { APIError, requestJSON, type Fetcher } from './auth';
import { createIdempotencyKey } from './capture-date-correction';

export type LibraryDerivativePreparationRunState =
  | 'queued'
  | 'freezing'
  | 'scheduling'
  | 'cancel_requested'
  | 'completed'
  | 'cancelled'
  | 'dead'
  | 'superseded';

export type LibraryDerivativePreparationProgress = {
  examined: number;
  frozen: number;
  processed: number;
  scheduled: number;
  already_ready: number;
  stale: number;
  ineligible: number;
};

export type LibraryDerivativePreparationExecutionProgress = {
  state: 'clean' | 'refreshing';
  queued: number;
  running: number;
  partial: number;
  completed: number;
  failed: number;
  superseded: number;
};

export type LibraryDerivativePreparationMeasurementDistribution = {
  samples: number;
  p50_ms: number;
  p95_ms: number;
};

export type LibraryDerivativePreparationMeasurements =
  | {
      state: 'unavailable';
      completed_operations: 0;
      failed_operations: number;
      published_output_bytes: '0';
    }
  | {
      state: 'observed';
      completed_operations: number;
      failed_operations: number;
      published_output_bytes: string;
      queue_wait: LibraryDerivativePreparationMeasurementDistribution;
      worker_elapsed: LibraryDerivativePreparationMeasurementDistribution;
    };

export type LibraryDerivativePreparationRun = {
  state: LibraryDerivativePreparationRunState;
  progress: LibraryDerivativePreparationProgress;
  execution?: LibraryDerivativePreparationExecutionProgress;
  readiness?: LibraryDerivativePreparationReadiness;
  preparation?: {
    plan_version: 2;
    mode: Exclude<LibraryDerivativePreparationMode, 'policy'>;
    initial_pass_complete: boolean;
  };
};

export type LibraryDerivativePreparationMode = 'policy' | 'single_preview_quick' | 'single_preview_direct';

export type LibraryDerivativePreparationReadiness = {
  state: 'clean' | 'refreshing';
  phase: 'capturing' | 'preparing' | 'completed' | 'completed_with_issues' | 'cancelled' | 'superseded' | 'dead';
  cohort_closed: boolean;
  total: number;
  initial_ready: number;
  final_ready: number;
  pending: number;
  failed: number;
  stale: number;
};

export type LibraryDerivativePreparationStatus = {
  generation: number;
  run?: LibraryDerivativePreparationRun;
  replayed?: boolean;
};

export type LibraryDerivativePreparationRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  idempotencyKey?: string;
};

const activeStates = new Set<LibraryDerivativePreparationRunState>([
  'queued',
  'freezing',
  'scheduling',
  'cancel_requested'
]);

const terminalStates = new Set<LibraryDerivativePreparationRunState>([
  'completed',
  'cancelled',
  'dead',
  'superseded'
]);

const runStates = new Set<LibraryDerivativePreparationRunState>([
  ...activeStates,
  ...terminalStates
]);

const statusKeys = ['generation', 'run', 'replayed'] as const;
const runKeys = ['state', 'progress', 'execution', 'readiness', 'preparation'] as const;
const preparationKeys = ['plan_version', 'mode', 'initial_pass_complete'] as const;
const readinessKeys = ['state', 'phase', 'cohort_closed', 'total', 'initial_ready', 'final_ready', 'pending', 'failed', 'stale'] as const;
const readinessPhases = new Set(['capturing', 'preparing', 'completed', 'completed_with_issues', 'cancelled', 'superseded', 'dead']);
const progressKeys = [
  'examined',
  'frozen',
  'processed',
  'scheduled',
  'already_ready',
  'stale',
  'ineligible'
] as const;
const executionKeys = ['state', 'queued', 'running', 'partial', 'completed', 'failed', 'superseded'] as const;
const measurementBaseKeys = ['state', 'completed_operations', 'failed_operations', 'published_output_bytes'] as const;
const measurementUnavailableKeys = measurementBaseKeys;
const measurementObservedKeys = [...measurementBaseKeys, 'queue_wait', 'worker_elapsed'] as const;
const measurementDistributionKeys = ['samples', 'p50_ms', 'p95_ms'] as const;

export async function getLibraryDerivativePreparation(
  libraryID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<LibraryDerivativePreparationStatus> {
  assertLibraryID(libraryID);
  return projectStatus(await requestJSON<unknown>(
    fetcher,
    preparationPath(libraryID),
    { cache: 'no-store', signal }
  ));
}

export async function getLibraryDerivativePreparationMeasurements(
  libraryID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<LibraryDerivativePreparationMeasurements> {
  assertLibraryID(libraryID);
  return projectMeasurements(await requestJSON<unknown>(
    fetcher,
    measurementsPath(libraryID),
    { cache: 'no-store', signal }
  ));
}

export async function startLibraryDerivativePreparation(
  libraryID: string,
  expectedGeneration: number,
  csrfToken: string,
  options: LibraryDerivativePreparationRequestOptions & { preparationMode?: LibraryDerivativePreparationMode } = {}
): Promise<LibraryDerivativePreparationStatus> {
  return mutateLibraryDerivativePreparation(libraryID, 'start', expectedGeneration, csrfToken, options);
}

export async function cancelLibraryDerivativePreparation(
  libraryID: string,
  expectedGeneration: number,
  csrfToken: string,
  options: LibraryDerivativePreparationRequestOptions = {}
): Promise<LibraryDerivativePreparationStatus> {
  return mutateLibraryDerivativePreparation(libraryID, 'cancel', expectedGeneration, csrfToken, options);
}

export async function retryLibraryDerivativePreparation(
  libraryID: string,
  expectedGeneration: number,
  csrfToken: string,
  options: LibraryDerivativePreparationRequestOptions = {}
): Promise<LibraryDerivativePreparationStatus> {
  return mutateLibraryDerivativePreparation(libraryID, 'retry', expectedGeneration, csrfToken, options);
}

export function createDerivativePreparationIdempotencyKey(): string {
  return createIdempotencyKey();
}

export function isLibraryDerivativePreparationActive(
  run?: LibraryDerivativePreparationRun
): boolean {
  return Boolean(run && activeStates.has(run.state));
}


export function isLibraryDerivativePreparationExecutionActive(
  execution?: LibraryDerivativePreparationExecutionProgress
): boolean {
  return Boolean(execution && (execution.state === 'refreshing' || execution.queued > 0 || execution.running > 0 || execution.partial > 0));
}

export function shouldPollLibraryDerivativePreparation(
  status: LibraryDerivativePreparationStatus | null
): boolean {
  const run = status?.run;
  return Boolean(run && (isLibraryDerivativePreparationActive(run) || isLibraryDerivativePreparationExecutionActive(run.execution) ||
    isLibraryDerivativePreparationReadinessActive(run.readiness)));
}

export function isLibraryDerivativePreparationReadinessActive(readiness?: LibraryDerivativePreparationReadiness): boolean {
  return Boolean(readiness && (readiness.state === 'refreshing' || readiness.phase === 'capturing' || readiness.phase === 'preparing'));
}

export function libraryDerivativePreparationReadinessLabel(readiness: LibraryDerivativePreparationReadiness): string {
  if (readiness.state === 'refreshing') return 'Checking current preview readiness. Counts will return when this check finishes.';
  switch (readiness.phase) {
    case 'capturing': return 'Capturing this run’s photos and preview choices. The total is still growing.';
    case 'preparing': return 'Preparing previews, then the selected formats for each photo.';
    case 'completed': return 'All selected previews are ready for this captured group.';
    case 'completed_with_issues': return 'Preparation finished with some photos needing attention. Ready previews remain usable.';
    case 'cancelled': return 'Preparation cancelled. Work already issued may finish; completed previews remain available.';
    case 'superseded': return 'This run’s settings or access changed. Start a new run with the current choices.';
    case 'dead': return 'Preparation stopped after bounded retries. Retry to continue this captured group.';
  }
}

export function libraryDerivativePreparationErrorMessage(error: unknown, action = 'load'): string {
  if (!(error instanceof APIError)) {
    return action === 'load'
      ? 'Historical image-preparation status could not be loaded. Try again shortly.'
      : 'Historical image preparation could not be changed. Try again shortly.';
  }
  if (error.status === 401) return 'Your session expired. Sign in again, then retry.';
  if (error.status === 403 || error.code === 'derivative_preparation_forbidden') {
    return 'Only an active owner or manager of this library can prepare historical photos.';
  }
  if (error.status === 404) return 'This library is no longer available. Reload the account page.';
  if (error.status === 409 || error.code === 'derivative_preparation_conflict') {
    return 'This preparation changed elsewhere. The current server state is being reloaded.';
  }
  if (error.status === 503 || error.code === 'derivative_preparation_unavailable') {
    return 'Historical image preparation is temporarily unavailable. Try again shortly.';
  }
  if (error.status === 400 || error.code === 'invalid_derivative_preparation_input') {
    return 'The server version is no longer current. Reload before trying again.';
  }
  return action === 'load'
    ? 'Historical image-preparation status could not be loaded. Try again shortly.'
    : 'Historical image preparation could not be changed. Try again shortly.';
}

export function libraryDerivativePreparationMeasurementsErrorMessage(error: unknown): string {
  if (error instanceof APIError) {
    if (error.status === 401) return 'Your session expired. Sign in again, then retry.';
    if (error.status === 403) return 'Only an active owner or manager of this library can view rendering measurements.';
    if (error.status === 404) return 'This library is no longer available. Reload the account page.';
    if (error.status === 503 || error.code === 'derivative_preparation_measurements_unavailable') {
      return 'Observed rendering measurements are temporarily unavailable. Try again shortly.';
    }
  }
  return 'Observed rendering measurements could not be loaded. Try again shortly.';
}

function preparationPath(libraryID: string): string {
  return `/api/v1/libraries/${encodeURIComponent(libraryID)}/derivative-preparation`;
}

function measurementsPath(libraryID: string): string {
  return `${preparationPath(libraryID)}/measurements`;
}

async function mutateLibraryDerivativePreparation(
  libraryID: string,
  action: 'start' | 'cancel' | 'retry',
  expectedGeneration: number,
  csrfToken: string,
  options: LibraryDerivativePreparationRequestOptions & { preparationMode?: LibraryDerivativePreparationMode }
): Promise<LibraryDerivativePreparationStatus> {
  assertLibraryID(libraryID);
  if (!Number.isSafeInteger(expectedGeneration) || expectedGeneration < 0) {
    throw new APIError('The preparation generation is invalid.', 400, 'invalid_generation');
  }
  const idempotencyKey = options.idempotencyKey ?? createDerivativePreparationIdempotencyKey();
  if (!isSafeIdempotencyKey(idempotencyKey)) {
    throw new APIError('The preparation request key is invalid.', 400, 'invalid_idempotency_key');
  }
  const mode = options.preparationMode;
  if ((mode !== undefined && mode !== 'policy' && mode !== 'single_preview_quick' && mode !== 'single_preview_direct') ||
      (action !== 'start' && mode !== undefined)) {
    throw new APIError('The preparation mode is invalid.', 400, 'invalid_preparation_mode');
  }
  return projectStatus(await requestJSON<unknown>(
    options.fetcher ?? fetch,
    `${preparationPath(libraryID)}/${action}`,
    {
      method: 'POST',
      cache: 'no-store',
      signal: options.signal,
      headers: {
        'Content-Type': 'application/json',
        'X-CSRF-Token': csrfToken,
        'Idempotency-Key': idempotencyKey
      },
      body: JSON.stringify({
        expected_generation: expectedGeneration,
        ...(mode === undefined || mode === 'policy' ? {} : { preparation_mode: mode })
      })
    }
  ));
}

function projectStatus(value: unknown): LibraryDerivativePreparationStatus {
  const record = exactRecord(value, statusKeys);
  if (!isNonnegativeSafeInteger(record.generation)) {
    throw new APIError('The historical image-preparation status is invalid.', 200, 'invalid_derivative_preparation_status');
  }
  if (record.run === undefined) {
    return {
      generation: record.generation,
      ...(record.replayed === undefined ? {} : { replayed: requiredBoolean(record.replayed) })
    };
  }
  if (record.run === null) invalidStatus();
  const run = projectRun(record.run);
  return {
    generation: record.generation,
    run,
    ...(record.replayed === undefined ? {} : { replayed: requiredBoolean(record.replayed) })
  };
}

function projectRun(value: unknown): LibraryDerivativePreparationRun {
  const record = exactRecord(value, runKeys);
  if (!isRunState(record.state)) invalidStatus();
  const progressRecord = exactRecord(record.progress, progressKeys);
  const progress = {
    examined: requiredCount(progressRecord.examined),
    frozen: requiredCount(progressRecord.frozen),
    processed: requiredCount(progressRecord.processed),
    scheduled: requiredCount(progressRecord.scheduled),
    already_ready: requiredCount(progressRecord.already_ready),
    stale: requiredCount(progressRecord.stale),
    ineligible: requiredCount(progressRecord.ineligible)
  };
  if (
    progress.examined !== progress.frozen + progress.ineligible ||
    progress.frozen > progress.examined ||
    progress.processed > progress.frozen ||
    progress.scheduled + progress.already_ready + progress.stale !== progress.processed
  ) invalidStatus();
  let execution: LibraryDerivativePreparationExecutionProgress | undefined;
  if (record.execution !== undefined) {
    if (record.execution === null) invalidStatus();
    const executionRecord = exactRecord(record.execution, executionKeys);
    if (executionRecord.state !== 'clean' && executionRecord.state !== 'refreshing') invalidStatus();
    execution = {
      state: executionRecord.state,
      queued: requiredCount(executionRecord.queued),
      running: requiredCount(executionRecord.running),
      partial: requiredCount(executionRecord.partial),
      completed: requiredCount(executionRecord.completed),
      failed: requiredCount(executionRecord.failed),
      superseded: requiredCount(executionRecord.superseded)
    };
    const executionTotal = execution.queued + execution.running + execution.partial + execution.completed + execution.failed + execution.superseded;
    if (progress.scheduled === 0 || (execution.state === 'clean' && executionTotal !== progress.scheduled) ||
        (execution.state === 'refreshing' && executionTotal !== 0)) {
      invalidStatus();
    }
  } else if (progress.scheduled > 0) {
    invalidStatus();
  }
  let readiness: LibraryDerivativePreparationReadiness | undefined;
  if (record.readiness !== undefined) {
    const next = exactRecord(record.readiness, readinessKeys);
    if ((next.state !== 'clean' && next.state !== 'refreshing') ||
        typeof next.phase !== 'string' || !readinessPhases.has(next.phase)) invalidStatus();
    readiness = {
      state: next.state,
      phase: next.phase as LibraryDerivativePreparationReadiness['phase'],
      cohort_closed: requiredBoolean(next.cohort_closed),
      total: requiredCount(next.total),
      initial_ready: requiredCount(next.initial_ready),
      final_ready: requiredCount(next.final_ready),
      pending: requiredCount(next.pending),
      failed: requiredCount(next.failed),
      stale: requiredCount(next.stale)
    };
    const outcomeTotal = readiness.final_ready + readiness.pending + readiness.failed + readiness.stale;
    const dynamicTotal = readiness.initial_ready + outcomeTotal;
    if (readiness.total !== progress.frozen || readiness.final_ready > readiness.initial_ready ||
        readiness.initial_ready > readiness.total ||
        (readiness.state === 'refreshing' ? dynamicTotal !== 0 : outcomeTotal !== readiness.total)) invalidStatus();
    if (readiness.state === 'clean' && (readiness.phase === 'completed' || readiness.phase === 'completed_with_issues')) {
      if (!readiness.cohort_closed || readiness.pending !== 0 ||
          (readiness.phase === 'completed' ? readiness.final_ready !== readiness.total : readiness.failed + readiness.stale === 0)) invalidStatus();
    }
  }
  let preparation: LibraryDerivativePreparationRun['preparation'];
  if (record.preparation !== undefined) {
    const next = exactRecord(record.preparation, preparationKeys);
    if (next.plan_version !== 2 || !readiness ||
        (next.mode !== 'single_preview_quick' && next.mode !== 'single_preview_direct')) invalidStatus();
    preparation = {
      plan_version: 2,
      mode: next.mode,
      initial_pass_complete: requiredBoolean(next.initial_pass_complete)
    };
  }
  return {
    state: record.state,
    progress,
    ...(execution === undefined ? {} : { execution }),
    ...(readiness === undefined ? {} : { readiness }),
    ...(preparation === undefined ? {} : { preparation })
  };
}

function projectMeasurements(value: unknown): LibraryDerivativePreparationMeasurements {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) invalidMeasurements();
  const record = value as Record<string, unknown>;
  if (record.state === 'unavailable') {
    exactMeasurementRecord(record, measurementUnavailableKeys);
    const completed = requiredMeasurementCount(record.completed_operations);
    const failed = requiredMeasurementCount(record.failed_operations);
    if (completed !== 0 || record.published_output_bytes !== '0') invalidMeasurements();
    return {
      state: 'unavailable',
      completed_operations: 0,
      failed_operations: failed,
      published_output_bytes: '0'
    };
  }
  if (record.state !== 'observed') invalidMeasurements();
  exactMeasurementRecord(record, measurementObservedKeys);
  const completed = requiredMeasurementCount(record.completed_operations);
  const failed = requiredMeasurementCount(record.failed_operations);
  if (completed === 0 || !isCanonicalDecimal(record.published_output_bytes)) invalidMeasurements();
  const queueWait = projectMeasurementDistribution(record.queue_wait, completed);
  const workerElapsed = projectMeasurementDistribution(record.worker_elapsed, completed);
  return {
    state: 'observed',
    completed_operations: completed,
    failed_operations: failed,
    published_output_bytes: record.published_output_bytes,
    queue_wait: queueWait,
    worker_elapsed: workerElapsed
  };
}

function projectMeasurementDistribution(value: unknown, completed: number): LibraryDerivativePreparationMeasurementDistribution {
  const record = exactMeasurementRecord(value, measurementDistributionKeys);
  const samples = requiredMeasurementCount(record.samples);
  const p50 = requiredMeasurementCount(record.p50_ms);
  const p95 = requiredMeasurementCount(record.p95_ms);
  if (samples !== completed || p50 > p95) invalidMeasurements();
  return { samples, p50_ms: p50, p95_ms: p95 };
}

function exactMeasurementRecord(value: unknown, keys: readonly string[]): Record<string, unknown> {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) invalidMeasurements();
  const record = value as Record<string, unknown>;
  if (Object.keys(record).length !== keys.length || Object.keys(record).some((key) => !keys.includes(key))) {
    invalidMeasurements();
  }
  return record;
}

function exactRecord(value: unknown, keys: readonly string[]): Record<string, unknown> {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) invalidStatus();
  const record = value as Record<string, unknown>;
  if (Object.keys(record).some((key) => !keys.includes(key))) invalidStatus();
  return record;
}

function requiredCount(value: unknown): number {
  if (!isNonnegativeSafeInteger(value)) invalidStatus();
  return value;
}

function requiredBoolean(value: unknown): boolean {
  if (typeof value !== 'boolean') invalidStatus();
  return value;
}

function isRunState(value: unknown): value is LibraryDerivativePreparationRunState {
  return typeof value === 'string' && runStates.has(value as LibraryDerivativePreparationRunState);
}

function invalidStatus(): never {
  throw new APIError('The historical image-preparation status is invalid.', 200, 'invalid_derivative_preparation_status');
}

function invalidMeasurements(): never {
  throw new APIError('The rendering measurements are invalid.', 200, 'invalid_derivative_preparation_measurements');
}

function isNonnegativeSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function requiredMeasurementCount(value: unknown): number {
  if (!isNonnegativeSafeInteger(value)) invalidMeasurements();
  return value;
}

function isCanonicalDecimal(value: unknown): value is string {
  return typeof value === 'string' && /^(?:0|[1-9][0-9]*)$/.test(value);
}

function isSafeIdempotencyKey(value: unknown): value is string {
  return typeof value === 'string' && /^[A-Za-z0-9][A-Za-z0-9._:-]{7,127}$/.test(value);
}

function assertLibraryID(value: string): void {
  if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(value)) {
    throw new APIError('The library identifier is invalid.', 400, 'invalid_library_id');
  }
}
