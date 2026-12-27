import type { Fetcher } from './auth';

export type { Fetcher } from './auth';

export type CaptureDateCorrectionOperation = 'set' | 'clear' | 'restore';

export type CaptureDateCorrection = {
  correction_revision_id: string;
  generation: number;
  operation: CaptureDateCorrectionOperation;
  observed_revision_id: string;
  created_at: string;
  created_by: string;
  captured_local?: string;
  captured_at?: string;
  offset_minutes?: number;
};

export type CaptureDateCorrectionStatus = {
  asset_id: string;
  revision_id: string;
  generation: number;
  history: CaptureDateCorrection[];
  active?: CaptureDateCorrection | null;
  replayed?: boolean;
};

export type SetCaptureDateCorrection = {
  revision_id: string;
  expected_generation: number;
  operation: 'set';
  captured_local: string;
  offset_minutes: number;
};

export type ClearCaptureDateCorrection = {
  revision_id: string;
  expected_generation: number;
  operation: 'clear';
};

export type RestoreCaptureDateCorrection = {
  revision_id: string;
  expected_generation: number;
  operation: 'restore';
  correction_revision_id: string;
};

export type CaptureDateCorrectionCommand =
  | SetCaptureDateCorrection
  | ClearCaptureDateCorrection
  | RestoreCaptureDateCorrection;

export class CaptureDateCorrectionError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: string,
    message = 'The capture date correction request could not be completed.'
  ) {
    super(message);
    this.name = 'CaptureDateCorrectionError';
  }
}

export function captureDateCorrectionErrorMessage(error: unknown): string {
  if (!(error instanceof CaptureDateCorrectionError)) {
    return 'The capture date correction could not be completed. Please try again.';
  }
  if (error.status === 401) return 'Your session has expired. Sign in again, then try again.';
  if (error.status === 403) return 'Your account cannot correct dates in this library.';
  if (error.status === 404) return 'This photograph is no longer available for correction.';
  if (error.status === 409 || error.code === 'capture_date_correction_conflict') {
    return 'This photograph changed. Reload its correction history before saving again.';
  }
  if (error.status === 400) return 'Enter a valid local date, time, and UTC offset.';
  return 'The capture date correction could not be completed. Please try again.';
}

export function isCaptureDateCorrectionConflict(error: unknown): boolean {
  return error instanceof CaptureDateCorrectionError &&
    (error.status === 409 || error.code === 'capture_date_correction_conflict');
}

export async function getCaptureDateCorrection(
  assetID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  timeoutMS = 10_000
): Promise<CaptureDateCorrectionStatus> {
  const controller = withTimeout(signal, timeoutMS);
  try {
    const response = await fetcher(
      `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/capture-date-correction`,
      {
        headers: { Accept: 'application/json' },
        credentials: 'same-origin',
        cache: 'no-store',
        signal: controller.signal
      }
    );
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw correctionError(response.status, payload);
    if (!isCaptureDateCorrectionStatus(payload, assetID)) {
      throw new CaptureDateCorrectionError(200, 'invalid_capture_date_correction');
    }
    return payload;
  } finally {
    controller.dispose();
  }
}

export async function updateCaptureDateCorrection(
  assetID: string,
  command: CaptureDateCorrectionCommand,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  idempotencyKey = createIdempotencyKey(),
  timeoutMS = 10_000
): Promise<CaptureDateCorrectionStatus> {
  if (!isCaptureDateCorrectionCommand(command)) {
    throw new CaptureDateCorrectionError(400, 'invalid_capture_date_correction');
  }
  if (!isNonemptySafeString(idempotencyKey)) {
    throw new CaptureDateCorrectionError(400, 'invalid_idempotency_key');
  }
  const controller = withTimeout(signal, timeoutMS);
  try {
    const response = await fetcher(
      `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/capture-date-correction`,
      {
        method: 'PUT',
        headers: {
          Accept: 'application/json',
          'Content-Type': 'application/json',
          'X-CSRF-Token': csrfToken,
          'Idempotency-Key': idempotencyKey
        },
        credentials: 'same-origin',
        body: JSON.stringify(command),
        signal: controller.signal
      }
    );
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw correctionError(response.status, payload);
    if (!isCaptureDateCorrectionStatus(payload, assetID)) {
      throw new CaptureDateCorrectionError(200, 'invalid_capture_date_correction');
    }
    return payload;
  } finally {
    controller.dispose();
  }
}

export function isCaptureDateCorrectionStatus(value: unknown, expectedAssetID?: string): value is CaptureDateCorrectionStatus {
  if (!hasExactKeys(value, ['asset_id', 'revision_id', 'generation', 'history'], ['active', 'replayed'])) return false;
  if (
    !isUUID(value.asset_id) ||
    (expectedAssetID !== undefined && value.asset_id !== expectedAssetID) ||
    !isUUID(value.revision_id) ||
    !isNonnegativeSafeInteger(value.generation) ||
    !Array.isArray(value.history) ||
    value.history.length > 50 ||
    !value.history.every((entry) => isCaptureDateCorrection(entry)) ||
    (value.active !== undefined && value.active !== null && !isCaptureDateCorrection(value.active)) ||
    (value.replayed !== undefined && typeof value.replayed !== 'boolean')
  ) return false;
  const generation = value.generation;
  return typeof generation === 'number' && value.history.every((entry) => entry.generation <= generation);
}

export function isCaptureDateCorrection(value: unknown): value is CaptureDateCorrection {
  if (!hasExactKeys(value, ['correction_revision_id', 'generation', 'operation', 'observed_revision_id', 'created_at', 'created_by'], ['captured_local', 'captured_at', 'offset_minutes'])) return false;
  if (
    !isUUID(value.correction_revision_id) ||
    !isPositiveSafeInteger(value.generation) ||
    !isUUID(value.observed_revision_id) ||
    !isRFC3339Instant(value.created_at) ||
    !isNonemptySafeString(value.created_by) ||
    (value.captured_local !== undefined && !isCanonicalLocalTimestamp(value.captured_local)) ||
    (value.captured_at !== undefined && !isRFC3339Instant(value.captured_at)) ||
    (value.offset_minutes !== undefined && !isOffsetMinutes(value.offset_minutes))
  ) return false;
  if (value.operation === 'clear') {
    return value.captured_local === undefined && value.captured_at === undefined && value.offset_minutes === undefined;
  }
  return (
    value.operation === 'set' || value.operation === 'restore'
  ) && value.captured_local !== undefined && value.captured_at !== undefined && value.offset_minutes !== undefined;
}

export function isCaptureDateCorrectionCommand(value: unknown): value is CaptureDateCorrectionCommand {
  if (!isRecord(value) || !isUUID(value.revision_id) || !isNonnegativeSafeInteger(value.expected_generation)) return false;
  if (value.operation === 'set') {
    return hasExactKeys(value, ['revision_id', 'expected_generation', 'operation', 'captured_local', 'offset_minutes']) &&
      isCanonicalLocalTimestamp(value.captured_local) && isOffsetMinutes(value.offset_minutes);
  }
  if (value.operation === 'clear') {
    return hasExactKeys(value, ['revision_id', 'expected_generation', 'operation']);
  }
  return value.operation === 'restore' &&
    hasExactKeys(value, ['revision_id', 'expected_generation', 'operation', 'correction_revision_id']) &&
    isUUID(value.correction_revision_id);
}

export function createIdempotencyKey(): string {
  const cryptoAPI = globalThis.crypto;
  if (cryptoAPI?.randomUUID) return cryptoAPI.randomUUID();
  throw new Error('Secure idempotency keys are unavailable.');
}

export function parseUTCOffset(value: string): number | null {
  const match = /^([+-])(\d{2}):(\d{2})$/.exec(value.trim());
  if (!match) return null;
  const hours = Number(match[2]);
  const minutes = Number(match[3]);
  const total = hours * 60 + minutes;
  const signed = match[1] === '-' ? -total : total;
  return hours <= 14 && minutes <= 59 && Math.abs(signed) <= 840 ? signed : null;
}

export function formatUTCOffset(minutes: number): string {
  const sign = minutes < 0 ? '-' : '+';
  const absolute = Math.abs(minutes);
  return `${sign}${String(Math.floor(absolute / 60)).padStart(2, '0')}:${String(absolute % 60).padStart(2, '0')}`;
}

export function isCanonicalLocalTimestamp(value: unknown): value is string {
  if (typeof value !== 'string') return false;
  const match = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})$/.exec(value);
  if (!match) return false;
  const [, yearText, monthText, dayText, hourText, minuteText, secondText] = match;
  const year = Number(yearText);
  const month = Number(monthText);
  const day = Number(dayText);
  const hour = Number(hourText);
  const minute = Number(minuteText);
  const second = Number(secondText);
  if (year < 1 || month < 1 || month > 12 || hour > 23 || minute > 59 || second > 59) return false;
  const daysInMonth = month === 2
    ? year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0) ? 29 : 28
    : [4, 6, 9, 11].includes(month) ? 30 : 31;
  return day >= 1 && day <= daysInMonth;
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

function correctionError(status: number, payload: unknown): CaptureDateCorrectionError {
  const code = isRecord(payload) && isRecord(payload.error) && typeof payload.error.code === 'string'
    ? payload.error.code
    : 'request_failed';
  return new CaptureDateCorrectionError(status, code);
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

function isRFC3339Instant(value: unknown): value is string {
  return typeof value === 'string' &&
    /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(value) &&
    !Number.isNaN(Date.parse(value));
}

function isOffsetMinutes(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= -840 && value <= 840;
}

function isPositiveSafeInteger(value: unknown): value is number {
  return isNonnegativeSafeInteger(value) && value > 0;
}

function isNonnegativeSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function isNonemptySafeString(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 512 && !/[\u0000-\u001f\u007f]/.test(value);
}
