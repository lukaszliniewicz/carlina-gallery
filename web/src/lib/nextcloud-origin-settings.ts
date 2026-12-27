import { APIError, requestJSON, type Fetcher } from './auth';

export type NextcloudOriginNetworkPolicy = 'public' | 'private_lan';
export type NextcloudOriginLifecycleState = 'staged' | 'active' | 'paused' | 'retired';
export type NextcloudOriginValidationState =
  | 'unvalidated_bootstrap'
  | 'unvalidated'
  | 'validated'
  | 'validation_failed';

export type NextcloudOriginAuthority = {
  generation: number;
  generation_id: string;
  digest: string;
};

export type NextcloudOriginDependencies = {
  linked_identity: boolean;
  live_connector: boolean;
  active_source: boolean;
  active_source_work: boolean;
  pending_upload: boolean;
  pending_mutation: boolean;
  active_validation: boolean;
  open_validation_outcome: boolean;
  pending_cleanup: boolean;
  pending_login_flow: boolean;
  current_runtime: boolean;
  blocked: boolean;
};

export type NextcloudOrigin = {
  origin_revision_id: string;
  canonical_origin: string;
  network_policy: NextcloudOriginNetworkPolicy;
  lifecycle_generation: number;
  state: NextcloudOriginLifecycleState;
  validation_state: NextcloudOriginValidationState;
  dependencies: NextcloudOriginDependencies;
};

export type NextcloudOriginSettings = {
  authority: NextcloudOriginAuthority;
  origins: NextcloudOrigin[];
};

export type NextcloudOriginStageInput = {
  expected_authority: NextcloudOriginAuthority;
  canonical_origin: string;
  network_policy: NextcloudOriginNetworkPolicy;
};

export type NextcloudOriginLifecycleInput = {
  expected_authority: NextcloudOriginAuthority;
  expected_lifecycle_generation: number;
  expected_lifecycle_state: NextcloudOriginLifecycleState;
};

export type NextcloudOriginActivateInput = NextcloudOriginLifecycleInput & {
  expected_lifecycle_state: 'staged';
};

export type NextcloudOriginValidationStart =
  | {
      state: 'issued';
      attempt_id: string;
      expires_at: string;
      login_url: string;
      browser_secret: string;
    }
  | {
      state: 'in_progress' | 'terminal';
      attempt_id: string;
      expires_at: string;
    };

export type NextcloudOriginValidationPoll =
  | { state: 'pending' }
  | { state: 'completed'; succeeded: boolean }
  | { state: 'cancelled' };

export type NextcloudOriginRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  /** Keep this value unchanged when retrying one logical command. */
  idempotencyKey?: string;
};

const policies = new Set<NextcloudOriginNetworkPolicy>(['public', 'private_lan']);
const lifecycleStates = new Set<NextcloudOriginLifecycleState>(['staged', 'active', 'paused', 'retired']);
const validationStates = new Set<NextcloudOriginValidationState>([
  'unvalidated_bootstrap',
  'unvalidated',
  'validated',
  'validation_failed'
]);
const identifierPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

/**
 * Generate a fresh printable key for one intended command. The alphabet is
 * deliberately header-safe and the length remains below the server's 128
 * byte request-id bound. Callers should retain the returned value only for
 * retries of that same command.
 */
export function newNextcloudOriginIdempotencyKey(): string {
  const bytes = new Uint8Array(32);
  if (globalThis.crypto?.getRandomValues) {
    globalThis.crypto.getRandomValues(bytes);
  } else {
    for (let index = 0; index < bytes.length; index += 1) {
      bytes[index] = Math.floor(Math.random() * 256);
    }
  }
  return Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('');
}

export async function getNextcloudOriginSettings(
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<NextcloudOriginSettings> {
  return projectSettings(
    await requestJSON<unknown>(fetcher, '/api/v1/admin/settings/nextcloud-origins', { signal })
  );
}

export async function stageNextcloudOrigin(
  input: NextcloudOriginStageInput,
  csrfToken: string,
  options: NextcloudOriginRequestOptions = {}
): Promise<NextcloudOriginSettings> {
  return commandStatus(
    '/api/v1/admin/settings/nextcloud-origins',
    input,
    csrfToken,
    options
  );
}

export async function pauseNextcloudOrigin(
  revisionID: string,
  input: NextcloudOriginLifecycleInput,
  csrfToken: string,
  options: NextcloudOriginRequestOptions = {}
): Promise<NextcloudOriginSettings> {
  return commandStatus(
    `/api/v1/admin/settings/nextcloud-origins/${encodeURIComponent(revisionID)}/pause`,
    input,
    csrfToken,
    options
  );
}

export async function resumeNextcloudOrigin(
  revisionID: string,
  input: NextcloudOriginLifecycleInput,
  csrfToken: string,
  options: NextcloudOriginRequestOptions = {}
): Promise<NextcloudOriginSettings> {
  return commandStatus(
    `/api/v1/admin/settings/nextcloud-origins/${encodeURIComponent(revisionID)}/resume`,
    input,
    csrfToken,
    options
  );
}

export async function retireNextcloudOrigin(
  revisionID: string,
  input: NextcloudOriginLifecycleInput,
  csrfToken: string,
  options: NextcloudOriginRequestOptions = {}
): Promise<NextcloudOriginSettings> {
  return commandStatus(
    `/api/v1/admin/settings/nextcloud-origins/${encodeURIComponent(revisionID)}/retire`,
    input,
    csrfToken,
    options
  );
}

export async function startNextcloudOriginValidation(
  revisionID: string,
  expectedAuthority: NextcloudOriginAuthority,
  csrfToken: string,
  options: NextcloudOriginRequestOptions = {}
): Promise<NextcloudOriginValidationStart> {
  const payload = await requestJSON<unknown>(
    fetcherOf(options),
    `/api/v1/admin/settings/nextcloud-origins/${encodeURIComponent(revisionID)}/validation`,
    mutation('POST', csrfToken, options, { expected_authority: expectedAuthority })
  );
  return projectValidationStart(payload);
}

export async function pollNextcloudOriginValidation(
  revisionID: string,
  attemptID: string,
  browserSecret: string,
  csrfToken: string,
  options: NextcloudOriginRequestOptions = {}
): Promise<NextcloudOriginValidationPoll> {
  if (!safeIdentifier(revisionID) || !safeIdentifier(attemptID) || !browserSecret.trim()) {
    throw invalidResponse('The validation attempt is invalid.');
  }
  return projectValidationPoll(
    await requestJSON<unknown>(
      fetcherOf(options),
      `/api/v1/admin/settings/nextcloud-origins/${encodeURIComponent(revisionID)}/validation/${encodeURIComponent(attemptID)}/poll`,
      {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'X-CSRF-Token': csrfToken
        },
        body: JSON.stringify({ browser_secret: browserSecret }),
        signal: options.signal
      }
    )
  );
}

export async function cancelNextcloudOriginValidation(
  revisionID: string,
  attemptID: string,
  browserSecret: string,
  csrfToken: string,
  options: NextcloudOriginRequestOptions = {}
): Promise<void> {
  if (!safeIdentifier(revisionID) || !safeIdentifier(attemptID) || !browserSecret.trim()) {
    throw invalidResponse('The validation attempt is invalid.');
  }
  await requestJSON<unknown>(
    fetcherOf(options),
    `/api/v1/admin/settings/nextcloud-origins/${encodeURIComponent(revisionID)}/validation/${encodeURIComponent(attemptID)}/cancel`,
    mutation('POST', csrfToken, options, { browser_secret: browserSecret })
  );
}

export async function activateNextcloudOrigin(
  revisionID: string,
  input: NextcloudOriginActivateInput,
  csrfToken: string,
  options: NextcloudOriginRequestOptions = {}
): Promise<NextcloudOriginSettings> {
  return commandStatus(
    `/api/v1/admin/settings/nextcloud-origins/${encodeURIComponent(revisionID)}/activate`,
    input,
    csrfToken,
    options
  );
}

async function commandStatus(
  path: string,
  body: unknown,
  csrfToken: string,
  options: NextcloudOriginRequestOptions
): Promise<NextcloudOriginSettings> {
  return projectSettings(
    await requestJSON<unknown>(
      fetcherOf(options),
      path,
      mutation('POST', csrfToken, options, body)
    )
  );
}

function mutation(
  method: string,
  csrfToken: string,
  options: NextcloudOriginRequestOptions,
  body: unknown
): RequestInit {
  const idempotencyKey = options.idempotencyKey ?? newNextcloudOriginIdempotencyKey();
  return {
    method,
    headers: {
      'Content-Type': 'application/json',
      'X-CSRF-Token': csrfToken,
      'Idempotency-Key': idempotencyKey
    },
    body: JSON.stringify(body),
    signal: options.signal
  };
}

function fetcherOf(options: NextcloudOriginRequestOptions): Fetcher {
  return options.fetcher ?? fetch;
}

function projectSettings(value: unknown): NextcloudOriginSettings {
  if (!isRecord(value) || !isAuthority(value.authority) || !Array.isArray(value.origins)) {
    throw invalidResponse('The Nextcloud origin settings response is invalid.');
  }
  const origins = value.origins.map(projectOrigin);
  if (origins.length > 64) throw invalidResponse('The Nextcloud origin settings response is too large.');
  return { authority: projectAuthority(value.authority), origins };
}

function projectOrigin(value: unknown): NextcloudOrigin {
  if (!isRecord(value)) throw invalidResponse('The Nextcloud origin response is invalid.');
  const origin = {
    origin_revision_id: value.origin_revision_id,
    canonical_origin: value.canonical_origin,
    network_policy: value.network_policy,
    lifecycle_generation: value.lifecycle_generation,
    state: value.state,
    validation_state: value.validation_state,
    dependencies: projectDependencies(value.dependencies)
  };
  if (
    !safeIdentifier(origin.origin_revision_id) ||
    !safeText(origin.canonical_origin) ||
    !policies.has(origin.network_policy as NextcloudOriginNetworkPolicy) ||
    !positiveSafeInteger(origin.lifecycle_generation) ||
    !lifecycleStates.has(origin.state as NextcloudOriginLifecycleState) ||
    !validationStates.has(origin.validation_state as NextcloudOriginValidationState)
  ) {
    throw invalidResponse('The Nextcloud origin response is invalid.');
  }
  return origin as NextcloudOrigin;
}

function projectDependencies(value: unknown): NextcloudOriginDependencies {
  const names: (keyof NextcloudOriginDependencies)[] = [
    'linked_identity',
    'live_connector',
    'active_source',
    'active_source_work',
    'pending_upload',
    'pending_mutation',
    'active_validation',
    'open_validation_outcome',
    'pending_cleanup',
    'pending_login_flow',
    'current_runtime',
    'blocked'
  ];
  if (!isRecord(value) || Object.keys(value).length !== names.length || names.some((name) => typeof value[name] !== 'boolean')) {
    throw invalidResponse('The Nextcloud origin dependencies response is invalid.');
  }
  const dependencies = Object.fromEntries(names.map((name) => [name, value[name]])) as NextcloudOriginDependencies;
  const derivedBlocked = names
    .filter((name) => name !== 'blocked')
    .some((name) => dependencies[name]);
  if (dependencies.blocked !== derivedBlocked) {
    throw invalidResponse('The Nextcloud origin dependencies response is inconsistent.');
  }
  return dependencies;
}

function projectAuthority(value: Record<string, unknown>): NextcloudOriginAuthority {
  return {
    generation: value.generation as number,
    generation_id: value.generation_id as string,
    digest: value.digest as string
  };
}

function isAuthority(value: unknown): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  return (
    positiveSafeInteger(value.generation) &&
    safeIdentifier(value.generation_id) &&
    typeof value.digest === 'string' &&
    /^[0-9a-f]{64}$/.test(value.digest)
  );
}

function projectValidationStart(value: unknown): NextcloudOriginValidationStart {
  if (!isRecord(value) || !safeIdentifier(value.attempt_id) || !safeDate(value.expires_at)) {
    throw invalidResponse('The validation response is invalid.');
  }
  if (value.state === 'issued') {
    if (!safeURL(value.login_url) || !safeSecret(value.browser_secret)) {
      throw invalidResponse('The validation response is invalid.');
    }
    return {
      state: 'issued',
      attempt_id: value.attempt_id,
      expires_at: value.expires_at,
      login_url: value.login_url,
      browser_secret: value.browser_secret
    };
  }
  if (value.state === 'in_progress' || value.state === 'terminal') {
    return { state: value.state, attempt_id: value.attempt_id, expires_at: value.expires_at };
  }
  throw invalidResponse('The validation response is invalid.');
}

function projectValidationPoll(value: unknown): NextcloudOriginValidationPoll {
  if (!isRecord(value)) throw invalidResponse('The validation poll response is invalid.');
  if (value.state === 'pending' || value.state === 'cancelled') {
    return { state: value.state };
  }
  if (value.state === 'completed' && typeof value.succeeded === 'boolean') {
    return { state: 'completed', succeeded: value.succeeded };
  }
  throw invalidResponse('The validation poll response is invalid.');
}

function invalidResponse(message: string): APIError {
  return new APIError(message, 200, 'invalid_nextcloud_origin_settings');
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function safeText(value: unknown): value is string {
  return typeof value === 'string' && value.trim().length > 0 && value.length <= 2048 && !/[\u0000-\u001f\u007f]/.test(value);
}

function safeIdentifier(value: unknown): value is string {
  return typeof value === 'string' && identifierPattern.test(value);
}

function positiveSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

function safeDate(value: unknown): value is string {
  return typeof value === 'string' && Number.isFinite(Date.parse(value));
}

function safeURL(value: unknown): value is string {
  if (typeof value !== 'string' || value.length > 2048) return false;
  try {
    const parsed = new URL(value);
    return parsed.protocol === 'https:';
  } catch {
    return false;
  }
}

function safeSecret(value: unknown): value is string {
  return typeof value === 'string' && value.length >= 16 && value.length <= 512 && !/[\u0000-\u001f\u007f]/.test(value);
}
