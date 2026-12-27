import { APIError, type AuthenticatedSession, type Fetcher } from './auth';

export type BootstrapClaimed = {
  state: 'claimed';
  expires_at: string;
};

export type BootstrapStatus = BootstrapClaimed | { state: 'closed' } | { state: 'unavailable' };

export type BootstrapAdministratorInput = {
  username: string;
  display_name: string;
  email?: string;
  password: string;
};

const rfc3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;

export async function getBootstrapStatus(fetcher: Fetcher = fetch): Promise<BootstrapStatus> {
  const payload = await bootstrapRequest(fetcher, '/api/v1/bootstrap/status', {
    method: 'GET',
    cache: 'no-store'
  }, 200);
  return parseBootstrapStatus(payload);
}

export async function claimBootstrap(
  proof: string,
  fetcher: Fetcher = fetch
): Promise<BootstrapClaimed> {
  const payload = await bootstrapRequest(fetcher, '/api/v1/bootstrap/claim', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ proof })
  }, 201);
  const status = parseBootstrapStatus(payload);
  if (status.state !== 'claimed') throw new Error('Unexpected bootstrap claim response');
  return status;
}

export async function createBootstrapAdministrator(
  input: BootstrapAdministratorInput,
  fetcher: Fetcher = fetch
): Promise<AuthenticatedSession> {
  const payload = await bootstrapRequest(
    fetcher,
    '/api/v1/bootstrap/administrator',
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(administratorPayload(input))
    },
    200
  );
  if (!isAuthenticatedSession(payload)) throw new Error('Unexpected bootstrap administrator response');
  return payload;
}

export function administratorPayload(input: BootstrapAdministratorInput): BootstrapAdministratorInput {
  return input.email === undefined || input.email === ''
    ? {
        username: input.username,
        display_name: input.display_name,
        password: input.password
      }
    : {
        username: input.username,
        display_name: input.display_name,
        email: input.email,
        password: input.password
      };
}

export function parseBootstrapStatus(value: unknown): BootstrapStatus {
  if (typeof value !== 'object' || value === null) throw new Error('Unexpected bootstrap status response');
  const candidate = value as { state?: unknown; expires_at?: unknown };
  if (candidate.state === 'closed' || candidate.state === 'unavailable') return { state: candidate.state };
  if (candidate.state === 'claimed' && isRFC3339(candidate.expires_at)) {
    return { state: 'claimed', expires_at: candidate.expires_at };
  }
  throw new Error('Unexpected bootstrap status response');
}

export function isAuthenticatedSession(value: unknown): value is AuthenticatedSession {
  if (!isRecord(value)) return false;
  const candidate = value;
  return (
    candidate.authenticated === true &&
    typeof candidate.csrf_token === 'string' &&
    isUser(candidate.user) &&
    isBrowserSession(candidate.session) &&
    Array.isArray(candidate.memberships) &&
    candidate.memberships.every(isMembership)
  );
}

function isUser(value: unknown): boolean {
  if (!isRecord(value)) return false;
  return (
    typeof value.id === 'string' &&
    typeof value.display_name === 'string' &&
    (value.state === 'active' || value.state === 'disabled') &&
    (value.system_role === 'user' || value.system_role === 'admin') &&
    typeof value.created_at === 'string' &&
    typeof value.updated_at === 'string' &&
    (value.username === undefined || typeof value.username === 'string') &&
    (value.email === undefined || typeof value.email === 'string') &&
    (value.disabled_at === undefined || typeof value.disabled_at === 'string')
  );
}

function isBrowserSession(value: unknown): boolean {
  if (!isRecord(value)) return false;
  return (
    typeof value.id === 'string' &&
    isUser(value.user) &&
    typeof value.created_at === 'string' &&
    typeof value.last_seen_at === 'string' &&
    typeof value.idle_expires_at === 'string' &&
    typeof value.absolute_expires_at === 'string'
  );
}

function isMembership(value: unknown): boolean {
  if (!isRecord(value)) return false;
  return (
    typeof value.library_id === 'string' &&
    typeof value.library_key === 'string' &&
    typeof value.library_name === 'string' &&
    (value.role === 'owner' || value.role === 'manager' || value.role === 'contributor' || value.role === 'viewer') &&
    (value.location_precision === 'exact' || value.location_precision === 'coarse' || value.location_precision === 'hidden') &&
    typeof value.revision === 'number'
  );
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null;
}

function isRFC3339(value: unknown): value is string {
  return typeof value === 'string' && rfc3339.test(value) && !Number.isNaN(Date.parse(value));
}

async function bootstrapRequest(
  fetcher: Fetcher,
  input: RequestInfo | URL,
  init: RequestInit,
  expectedStatus?: number
): Promise<unknown> {
  const response = await fetcher(input, {
    credentials: 'same-origin',
    cache: 'no-store',
    ...init,
    headers: { Accept: 'application/json', ...init.headers }
  });
  if (!response.ok) throw await bootstrapAPIError(response);
  if (expectedStatus !== undefined && response.status !== expectedStatus) {
    throw new Error(`Unexpected bootstrap response (${response.status})`);
  }
  return response.json();
}

async function bootstrapAPIError(response: Response): Promise<APIError> {
  let code = 'request_failed';
  let message = `Request failed (${response.status})`;
  try {
    const payload = (await response.json()) as { error?: { code?: unknown; message?: unknown } };
    if (typeof payload.error?.code === 'string') code = payload.error.code;
    if (typeof payload.error?.message === 'string') message = payload.error.message;
  } catch {
    // A proxy may return a non-JSON body. Keep the generic error in that case.
  }
  return new APIError(message, response.status, code);
}
