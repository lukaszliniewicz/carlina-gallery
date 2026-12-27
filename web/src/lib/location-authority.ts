import { APIError, type Fetcher } from './auth';

/** The private, owner/manager-only location authority projection. */
export type LocationCoordinateMode = 'source' | 'manual';
export type LocationReleasePolicy = 'exact' | 'coarse' | 'hidden';
export type LocationAuthorityOperation = 'set' | 'source' | 'restore';

export type LocationPoint = {
  latitude: number;
  longitude: number;
};

export type LocationAuthorityHistoryEntry = {
  authority_revision_id: string;
  generation: number;
  operation: LocationAuthorityOperation;
  coordinate_mode: LocationCoordinateMode;
  release_policy: LocationReleasePolicy;
  observed_revision_id: string;
  manual?: LocationPoint | null;
  created_by: string;
  created_at: string;
};

export type LocationAuthorityStatus = {
  asset_id: string;
  revision_id: string;
  library_id: string;
  generation: number;
  current_authority_revision_id: string | null;
  coordinate_mode: LocationCoordinateMode;
  release_policy: LocationReleasePolicy;
  source?: LocationPoint | null;
  manual?: LocationPoint | null;
  effective?: LocationPoint | null;
  history: LocationAuthorityHistoryEntry[];
  replayed?: boolean;
};

export type LocationSetCommand = {
  expected_revision_id: string;
  expected_generation: number;
  operation: 'set';
  latitude: number;
  longitude: number;
  release_policy: LocationReleasePolicy;
};

export type LocationSourceCommand = {
  expected_revision_id: string;
  expected_generation: number;
  operation: 'source';
  release_policy: LocationReleasePolicy;
};

export type LocationRestoreCommand = {
  expected_revision_id: string;
  expected_generation: number;
  operation: 'restore';
  restore_authority_revision_id: string;
};

export type LocationAuthorityCommand = LocationSetCommand | LocationSourceCommand | LocationRestoreCommand;

export type LocationAuthorityRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  idempotencyKey?: string;
};

export class LocationAuthorityError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: string,
    message = 'The photo location request could not be completed.'
  ) {
    super(message);
    this.name = 'LocationAuthorityError';
  }
}

export function locationAuthorityErrorMessage(error: unknown): string {
  if (error instanceof LocationAuthorityError || error instanceof APIError) {
    if (error.status === 401) return 'Your session has expired. Sign in again, then try again.';
    if (error.status === 403) return 'Your account cannot edit locations in this library.';
    if (error.status === 404) return 'This photograph is no longer available for location editing.';
    if (error.status === 409 || error.code === 'location_authority_conflict') {
      return 'This photograph changed elsewhere. Reload its location authority before saving again.';
    }
    if (error.status === 400) return 'Enter a valid latitude, longitude, and privacy setting.';
  }
  return 'The photo location request could not be completed. Please try again.';
}

export function isLocationAuthorityConflict(error: unknown): boolean {
  return (error instanceof LocationAuthorityError || error instanceof APIError) &&
    (error.status === 409 || error.code === 'location_authority_conflict');
}

export async function getLocationAuthority(
  assetID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  timeoutMS = 10_000
): Promise<LocationAuthorityStatus> {
  const controller = withTimeout(signal, timeoutMS);
  try {
    const response = await fetcher(locationPath(assetID), {
      headers: { Accept: 'application/json' },
      credentials: 'same-origin',
      cache: 'no-store',
      signal: controller.signal
    });
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw locationAuthorityError(response.status, payload);
    if (!isLocationAuthorityStatus(payload, assetID)) {
      throw new LocationAuthorityError(200, 'invalid_location_authority_status');
    }
    return payload;
  } finally {
    controller.dispose();
  }
}

export async function updateLocationAuthority(
  assetID: string,
  command: LocationAuthorityCommand,
  csrfToken: string,
  options: LocationAuthorityRequestOptions = {}
): Promise<LocationAuthorityStatus> {
  if (!isLocationAuthorityCommand(command)) {
    throw new LocationAuthorityError(400, 'invalid_location_authority_command');
  }
  const idempotencyKey = options.idempotencyKey ?? createLocationAuthorityIdempotencyKey();
  if (!isSafeIdempotencyKey(idempotencyKey)) {
    throw new LocationAuthorityError(400, 'invalid_idempotency_key');
  }
  const controller = withTimeout(options.signal, 10_000);
  try {
    const response = await (options.fetcher ?? fetch)(locationPath(assetID), {
      method: 'PUT',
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
    });
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw locationAuthorityError(response.status, payload);
    if (!isLocationAuthorityStatus(payload, assetID)) {
      throw new LocationAuthorityError(200, 'invalid_location_authority_status');
    }
    return payload;
  } finally {
    controller.dispose();
  }
}

export function isLocationAuthorityStatus(value: unknown, expectedAssetID?: string): value is LocationAuthorityStatus {
  if (!hasExactKeys(value, [
    'asset_id', 'revision_id', 'library_id', 'generation',
    'current_authority_revision_id', 'coordinate_mode', 'release_policy', 'history'
  ], ['source', 'manual', 'effective', 'replayed'])) return false;
  if (
    !isUUID(value.asset_id) ||
    (expectedAssetID !== undefined && value.asset_id !== expectedAssetID) ||
    !isUUID(value.revision_id) ||
    !isUUID(value.library_id) ||
    !isNonnegativeSafeInteger(value.generation) ||
    (value.current_authority_revision_id !== null && !isUUID(value.current_authority_revision_id)) ||
    !isCoordinateMode(value.coordinate_mode) ||
    !isReleasePolicy(value.release_policy) ||
    !isOptionalPoint(value.source) ||
    !isOptionalPoint(value.manual) ||
    !isOptionalPoint(value.effective) ||
    !Array.isArray(value.history) ||
    value.history.length > 50 ||
    !value.history.every(isLocationAuthorityHistoryEntry) ||
    (value.replayed !== undefined && typeof value.replayed !== 'boolean')
  ) return false;

  const generation = value.generation;
  if (generation === 0) {
    if (value.current_authority_revision_id != null || value.history.length !== 0 || value.manual != null) return false;
  } else if (value.current_authority_revision_id == null) {
    return false;
  }
  if (value.coordinate_mode === 'manual' && value.manual == null) return false;
  if (value.coordinate_mode === 'source' && value.manual != null) return false;
  return value.history.every((entry) => entry.generation <= generation);
}

export function isLocationAuthorityHistoryEntry(value: unknown): value is LocationAuthorityHistoryEntry {
  if (!hasExactKeys(value, [
    'authority_revision_id', 'generation', 'operation', 'coordinate_mode', 'release_policy', 'observed_revision_id', 'created_by', 'created_at'
  ], ['manual'])) return false;
  return isUUID(value.authority_revision_id) &&
    isPositiveSafeInteger(value.generation) &&
    isLocationAuthorityOperation(value.operation) &&
    isCoordinateMode(value.coordinate_mode) &&
    isReleasePolicy(value.release_policy) &&
    isUUID(value.observed_revision_id) &&
    isOptionalPoint(value.manual) &&
    isSafeActorText(value.created_by) &&
    isRFC3339Instant(value.created_at) &&
    ((value.coordinate_mode === 'manual' && value.manual != null) || (value.coordinate_mode === 'source' && value.manual == null));
}

export function isLocationAuthorityCommand(value: unknown): value is LocationAuthorityCommand {
  if (!isRecord(value) || !isUUID(value.expected_revision_id) || !isNonnegativeSafeInteger(value.expected_generation)) return false;
  if (value.operation === 'set') {
    return hasExactKeys(value, ['expected_revision_id', 'expected_generation', 'operation', 'latitude', 'longitude', 'release_policy']) &&
      isCoordinate(value.latitude, -90, 90) && isCoordinate(value.longitude, -180, 180) && isReleasePolicy(value.release_policy);
  }
  if (value.operation === 'source') {
    return hasExactKeys(value, ['expected_revision_id', 'expected_generation', 'operation', 'release_policy']) &&
      isReleasePolicy(value.release_policy);
  }
  return value.operation === 'restore' &&
    hasExactKeys(value, ['expected_revision_id', 'expected_generation', 'operation', 'restore_authority_revision_id']) &&
    isUUID(value.restore_authority_revision_id);
}

export function createLocationAuthorityIdempotencyKey(): string {
  if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
  throw new Error('Secure idempotency keys are unavailable.');
}

export function isLocationPoint(value: unknown): value is LocationPoint {
  return isRecord(value) && hasExactKeys(value, ['latitude', 'longitude']) &&
    isCoordinate(value.latitude, -90, 90) && isCoordinate(value.longitude, -180, 180);
}

function locationPath(assetID: string): string {
  if (!isUUID(assetID)) throw new LocationAuthorityError(400, 'invalid_asset_id');
  return `/api/v1/gallery/assets/${encodeURIComponent(assetID)}/location`;
}

function locationAuthorityError(status: number, payload: unknown): LocationAuthorityError {
  const code = isRecord(payload) && isRecord(payload.error) && typeof payload.error.code === 'string'
    ? payload.error.code
    : 'request_failed';
  const message = isRecord(payload) && isRecord(payload.error) && typeof payload.error.message === 'string'
    ? payload.error.message
    : undefined;
  return new LocationAuthorityError(status, code, message);
}

function hasExactKeys(value: unknown, required: string[], optional: string[] = []): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const keys = Object.keys(value);
  return required.every((key) => Object.hasOwn(value, key)) && keys.every((key) => required.includes(key) || optional.includes(key));
}

function isOptionalPoint(value: unknown): value is LocationPoint | null | undefined {
  return value === undefined || value === null || isLocationPoint(value);
}

function isCoordinate(value: unknown, minimum: number, maximum: number): value is number {
  return typeof value === 'number' && Number.isFinite(value) && value >= minimum && value <= maximum;
}

function isCoordinateMode(value: unknown): value is LocationCoordinateMode {
  return value === 'source' || value === 'manual';
}

function isReleasePolicy(value: unknown): value is LocationReleasePolicy {
  return value === 'exact' || value === 'coarse' || value === 'hidden';
}

function isLocationAuthorityOperation(value: unknown): value is LocationAuthorityOperation {
  return value === 'set' || value === 'source' || value === 'restore';
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value);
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
  return typeof value === 'string' && value.length >= 16 && value.length <= 200 && !/[\u0000-\u001f\u007f]/.test(value);
}

function isPositiveSafeInteger(value: unknown): value is number {
  return isNonnegativeSafeInteger(value) && value > 0;
}

function isNonnegativeSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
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

async function readJSON(response: Response): Promise<unknown> {
  try { return await response.json(); } catch { return undefined; }
}
