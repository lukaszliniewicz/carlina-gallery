import { APIError, requestJSON, type Fetcher } from './auth';

export type CaptureTimezonePolicy = {
  generation: number;
  timezone: string | null;
  tzdata_version?: string;
  rebuild_required: boolean;
};

export type CaptureTimezoneProgress = {
  status: 'queued' | 'running' | 'dead' | 'cancelled';
  eligible: number;
  completed: number;
  resolved: number;
  ambiguous: number;
  nonexistent: number;
};

export type CaptureTimezoneStatus = {
  generation: number;
  active?: CaptureTimezonePolicy;
  pending?: CaptureTimezonePolicy;
  progress?: CaptureTimezoneProgress;
};

export type CaptureTimezoneOptions = {
  tzdata_version: string;
  timezones: string[];
};

const policyKeys = ['generation', 'timezone', 'tzdata_version', 'rebuild_required'];
const progressKeys = ['status', 'eligible', 'completed', 'resolved', 'ambiguous', 'nonexistent'];
const statusKeys = ['generation', 'active', 'pending', 'progress'];
const optionsKeys = ['tzdata_version', 'timezones'];
const progressStates = new Set<CaptureTimezoneProgress['status']>([
  'queued',
  'running',
  'dead',
  'cancelled'
]);

export async function getCaptureTimezoneStatus(
  libraryID: string,
  fetcher: Fetcher = fetch
): Promise<CaptureTimezoneStatus> {
  return projectStatus(
    await requestJSON<unknown>(fetcher, `${captureTimezonePath(libraryID)}`)
  );
}

export async function getCaptureTimezoneOptions(
  libraryID: string,
  fetcher: Fetcher = fetch
): Promise<CaptureTimezoneOptions> {
  return projectOptions(
    await requestJSON<unknown>(fetcher, `${captureTimezonePath(libraryID)}/options`)
  );
}

export async function updateCaptureTimezone(
  libraryID: string,
  timezone: string | null,
  expectedGeneration: number,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<CaptureTimezoneStatus> {
  if (!Number.isSafeInteger(expectedGeneration) || expectedGeneration < 0) {
    throw new Error('The timezone policy version is invalid. Reload before saving.');
  }
  if (timezone !== null && !isCanonicalZone(timezone)) {
    throw new Error('Choose a timezone supplied by this server.');
  }
  return projectStatus(
    await requestJSON<unknown>(fetcher, captureTimezonePath(libraryID), {
      ...mutation('PUT', csrfToken),
      body: JSON.stringify({ timezone, expected_generation: expectedGeneration })
    })
  );
}

export async function cancelCaptureTimezone(
  libraryID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<CaptureTimezoneStatus> {
  return projectStatus(
    await requestJSON<unknown>(fetcher, `${captureTimezonePath(libraryID)}/cancel`, mutation('POST', csrfToken))
  );
}

export async function retryCaptureTimezone(
  libraryID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<CaptureTimezoneStatus> {
  return projectStatus(
    await requestJSON<unknown>(fetcher, `${captureTimezonePath(libraryID)}/retry`, mutation('POST', csrfToken))
  );
}

// Keep server text and proxy bodies out of presentation. APIError.message is
// intentionally not used because only the closed status/code contract is safe
// to surface in this recovery-oriented owner workflow.
export function captureTimezoneErrorMessage(error: unknown, action = 'load'): string {
  if (!(error instanceof APIError)) {
    return action === 'load'
      ? 'Capture timezone settings could not be loaded. Try again shortly.'
      : 'Capture timezone settings could not be changed. Try again shortly.';
  }
  if (error.status === 401) return 'Your session expired. Sign in again, then retry.';
  if (error.status === 403 || error.code === 'capture_timezone_forbidden') {
    return 'Only an active owner of this library can manage its capture timezone.';
  }
  if (error.status === 409 || error.code === 'capture_timezone_conflict') {
    return 'This policy changed elsewhere. The current server state is being reloaded.';
  }
  if (error.status === 503 || error.code === 'capture_timezone_unavailable') {
    return 'The server timezone authority is temporarily unavailable. Try again shortly.';
  }
  if (error.status === 400 || error.code === 'invalid_capture_timezone_input') {
    return 'Choose a listed timezone and reload before trying again.';
  }
  return action === 'load'
    ? 'Capture timezone settings could not be loaded. Try again shortly.'
    : 'Capture timezone settings could not be changed. Try again shortly.';
}

function captureTimezonePath(libraryID: string): string {
  if (!libraryID.trim()) throw new Error('The library identifier is missing.');
  return `/api/v1/libraries/${encodeURIComponent(libraryID)}/capture-timezone`;
}

function mutation(method: string, csrfToken: string): RequestInit {
  return {
    method,
    headers: {
      'Content-Type': 'application/json',
      'X-CSRF-Token': csrfToken
    }
  };
}

function projectOptions(value: unknown): CaptureTimezoneOptions {
  const record = exactRecord(value, 'capture timezone options', optionsKeys);
  const version = requiredTZDataVersion(record.tzdata_version);
  if (!Array.isArray(record.timezones) || record.timezones.length === 0) {
    throw new Error('Unexpected capture timezone list.');
  }
  const timezones = record.timezones.map((timezone) => {
    if (typeof timezone !== 'string' || !isCanonicalZone(timezone)) {
      throw new Error('Unexpected capture timezone value.');
    }
    return timezone;
  });
  if (new Set(timezones).size !== timezones.length || !isStrictlySorted(timezones)) {
    throw new Error('Unexpected capture timezone ordering.');
  }
  return { tzdata_version: version, timezones: [...timezones] };
}

function projectStatus(value: unknown): CaptureTimezoneStatus {
  const record = exactRecord(value, 'capture timezone status', statusKeys);
  const active = optionalPolicy(record.active, 'active capture timezone policy');
  const pending = optionalPolicy(record.pending, 'pending capture timezone policy');
  const progress = optionalProgress(record.progress);
  if ((pending === undefined) !== (progress === undefined)) {
    throw new Error('Unexpected capture timezone progress state.');
  }
  return {
    generation: safeGeneration(record.generation),
    ...(active ? { active } : {}),
    ...(pending ? { pending } : {}),
    ...(progress ? { progress } : {})
  };
}

function optionalPolicy(value: unknown, name: string): CaptureTimezonePolicy | undefined {
  if (value === undefined) return undefined;
  const record = exactRecord(value, name, policyKeys);
  if (typeof record.timezone !== 'string' && record.timezone !== null) {
    throw new Error(`Unexpected ${name} timezone.`);
  }
  if (typeof record.timezone === 'string' && !isCanonicalZone(record.timezone)) {
    throw new Error(`Unexpected ${name} timezone.`);
  }
  const version = record.tzdata_version === undefined ? undefined : requiredTZDataVersion(record.tzdata_version);
  if ((record.timezone === null) !== (version === undefined)) {
    throw new Error(`Unexpected ${name} timezone authority.`);
  }
  return {
    generation: safeGeneration(record.generation),
    timezone: record.timezone,
    ...(version ? { tzdata_version: version } : {}),
    rebuild_required: record.rebuild_required === undefined ? false : requiredBoolean(record.rebuild_required, 'rebuild required')
  };
}

function optionalProgress(value: unknown): CaptureTimezoneProgress | undefined {
  if (value === undefined) return undefined;
  const record = exactRecord(value, 'capture timezone progress', progressKeys);
  const status = requiredText(record.status, 'capture timezone progress status') as CaptureTimezoneProgress['status'];
  if (!progressStates.has(status)) throw new Error('Unexpected capture timezone progress status.');
  const eligible = safeGeneration(record.eligible);
  const completed = safeGeneration(record.completed);
  const resolved = safeGeneration(record.resolved);
  const ambiguous = safeGeneration(record.ambiguous);
  const nonexistent = safeGeneration(record.nonexistent);
  if (completed > eligible || resolved + ambiguous + nonexistent !== completed) {
    throw new Error('Unexpected capture timezone progress totals.');
  }
  return { status, eligible, completed, resolved, ambiguous, nonexistent };
}

function exactRecord(value: unknown, name: string, allowedKeys: readonly string[]): Record<string, unknown> {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) {
    throw new Error(`Unexpected ${name} response.`);
  }
  const record = value as Record<string, unknown>;
  if (Object.keys(record).some((key) => !allowedKeys.includes(key))) {
    throw new Error(`Unexpected ${name} response.`);
  }
  return record;
}

function safeGeneration(value: unknown): number {
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < 0) {
    throw new Error('Unexpected capture timezone generation.');
  }
  return value;
}

function requiredTZDataVersion(value: unknown): string {
  const version = requiredText(value, 'capture timezone data version');
  if (!/^[a-z0-9.-]{2,32}$/.test(version)) throw new Error('Unexpected capture timezone data version.');
  return version;
}

function requiredText(value: unknown, name: string): string {
  if (typeof value !== 'string' || !value.trim()) throw new Error(`Unexpected ${name}.`);
  return value;
}

function requiredBoolean(value: unknown, name: string): boolean {
  if (typeof value !== 'boolean') throw new Error(`Unexpected ${name}.`);
  return value;
}

function isCanonicalZone(value: string): boolean {
  if (value.length === 0 || value.length > 128) return false;
  return value.split('/').every(
    (segment) =>
      segment.length > 0 &&
      segment.length <= 64 &&
      segment !== '.' &&
      segment !== '..' &&
      /^[A-Za-z0-9_.+-]+$/.test(segment)
  );
}

function isStrictlySorted(values: readonly string[]): boolean {
  return values.every((value, index) => index === 0 || values[index - 1] < value);
}
