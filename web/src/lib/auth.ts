import { language } from './text';

export type SystemRole = 'user' | 'admin';
export type UserState = 'active' | 'disabled';

export type User = {
  id: string;
  username?: string;
  display_name: string;
  email?: string;
  state: UserState;
  system_role: SystemRole;
  /** Whether this person may connect programs. Administrators always may. */
  programs?: boolean;
  created_at: string;
  updated_at: string;
  disabled_at?: string;
};

export type Membership = {
  library_id: string;
  library_key: string;
  library_name: string;
  role: 'owner' | 'manager' | 'contributor' | 'viewer';
  location_precision: 'exact' | 'coarse' | 'hidden';
  revision: number;
};

export type CreateInitialLibraryResult = {
  membership: Membership;
  created: boolean;
};

export type BrowserSession = {
  id: string;
  user: User;
  created_at: string;
  last_seen_at: string;
  idle_expires_at: string;
  absolute_expires_at: string;
};

export type AuthenticatedSession = {
  authenticated: true;
  user: User;
  session: BrowserSession;
  memberships: Membership[];
  csrf_token: string;
};

export type AnonymousSession = { authenticated: false };
export type SessionState = AuthenticatedSession | AnonymousSession;

/** What this gallery can do. */
export type PublicConfig = {
  nextcloud_linking_enabled: boolean;
  source_management_enabled: boolean;
  browser_upload_enabled: boolean;
  taxonomy_tags_enabled: boolean;
  search_results_enabled: boolean;
  /** The gallery looks for faces. */
  people?: boolean;
  /** There is a folder whose files the gallery may change. */
  manage_files?: boolean;
};

export type LibraryMember = {
  user_id: string;
  username?: string;
  display_name: string;
  user_state: UserState;
  role: Membership['role'];
  location_precision: Membership['location_precision'];
  revision: number;
};

export type LibraryDirectory = {
  library_id: string;
  library_key: string;
  name: string;
  members: LibraryMember[];
};

export type ConnectorAccount = {
  id: string;
  provider: 'nextcloud';
  server_url: string;
  external_subject: string;
  login_name: string;
  display_name?: string;
  capabilities: Record<string, unknown>;
  state: 'active' | 'reauthorization_required';
  created_at: string;
  verified_at: string;
  updated_at: string;
};

export type NextcloudFlowStart = {
  flow_id: string;
  intent: 'login' | 'link';
  login_url: string;
  expires_at: string;
  browser_secret: string;
};

export type NextcloudPollResult =
  | { state: 'pending' }
  | ({ state: 'completed'; connector: ConnectorAccount } & Partial<AuthenticatedSession>);

export type CreateUserInput = {
  username: string;
  display_name: string;
  email?: string;
  system_role: SystemRole;
  password: string;
};

export type Fetcher = (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;

export class APIError extends Error {
  constructor(
    message: string,
    public readonly status: number,
    public readonly code: string,
    /** Whatever else the server says about it */
    public readonly details: Record<string, unknown> = {}
  ) {
    super(message);
    this.name = 'APIError';
  }
}

export async function getPublicConfig(fetcher: Fetcher = fetch): Promise<PublicConfig> {
  return requestJSON<PublicConfig>(fetcher, '/api/v1/config/public');
}

export async function getSession(fetcher: Fetcher = fetch): Promise<SessionState> {
  return requestJSON<SessionState>(fetcher, '/api/v1/auth/session');
}

/** A new gallery has no accounts, so nobody can sign in yet. The first one can be created for an hour after a start. */
export async function firstAccount(fetcher: Fetcher = fetch): Promise<'there' | 'needed' | 'closed'> {
  const setup = await requestJSON<{ administrator_needed: boolean; closed: boolean }>(fetcher, '/api/v1/setup');
  return !setup.administrator_needed ? 'there' : setup.closed ? 'closed' : 'needed';
}

export async function createFirstAdministrator(
  input: { username: string; display_name: string; password: string },
  fetcher: Fetcher = fetch
): Promise<AuthenticatedSession> {
  return requestJSON<AuthenticatedSession>(fetcher, '/api/v1/setup/administrator', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input)
  });
}

export function canCreateInitialLibrary(session: AuthenticatedSession): boolean {
  return session.user.system_role === 'admin' && session.memberships.length === 0;
}

export async function createInitialLibrary(
  name: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<CreateInitialLibraryResult> {
  return requestJSON<CreateInitialLibraryResult>(fetcher, '/api/v1/onboarding/library', {
    ...mutation('POST', csrfToken),
    body: JSON.stringify({ name, language })
  });
}

export async function login(
  username: string,
  password: string,
  fetcher: Fetcher = fetch
): Promise<AuthenticatedSession> {
  return requestJSON<AuthenticatedSession>(fetcher, '/api/v1/auth/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ username, password })
  });
}

export async function logout(csrfToken: string, fetcher: Fetcher = fetch): Promise<void> {
  await requestJSON(fetcher, '/api/v1/auth/logout', mutation('POST', csrfToken));
}

export async function listUsers(
  fetcher: Fetcher = fetch
): Promise<{ users: User[] }> {
  return requestJSON(fetcher, '/api/v1/admin/users');
}

export async function createUser(
  input: CreateUserInput,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<User> {
  return requestJSON(fetcher, '/api/v1/admin/users', {
    ...mutation('POST', csrfToken),
    body: JSON.stringify(input)
  });
}

export async function disableUser(
  userID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<void> {
  await requestJSON(
    fetcher,
    `/api/v1/admin/users/${encodeURIComponent(userID)}/disable`,
    mutation('POST', csrfToken)
  );
}

export async function listLibraryDirectory(
  fetcher: Fetcher = fetch
): Promise<{ libraries: LibraryDirectory[] }> {
  return requestJSON(fetcher, '/api/v1/admin/libraries');
}

/** `seen` is the revision of the membership on the page, or 0 if there was none. If it is another one by now, the server says no. */
export async function setMembership(
  libraryID: string,
  userID: string,
  role: Membership['role'],
  locationPrecision: Membership['location_precision'],
  seen: number | undefined,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<Membership> {
  return requestJSON(
    fetcher,
    `/api/v1/admin/libraries/${encodeURIComponent(libraryID)}/members/${encodeURIComponent(userID)}`,
    {
      ...mutation('PUT', csrfToken),
      body: JSON.stringify({ role, location_precision: locationPrecision, revision: seen })
    }
  );
}

export async function revokeMembership(
  libraryID: string,
  userID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<void> {
  await requestJSON(
    fetcher,
    `/api/v1/admin/libraries/${encodeURIComponent(libraryID)}/members/${encodeURIComponent(userID)}`,
    mutation('DELETE', csrfToken)
  );
}

export async function listConnectors(
  fetcher: Fetcher = fetch
): Promise<{ connectors: ConnectorAccount[] }> {
  return requestJSON(fetcher, '/api/v1/connectors');
}

export async function startNextcloudFlow(
  intent: 'login' | 'link',
  csrfToken = '',
  fetcher: Fetcher = fetch
): Promise<NextcloudFlowStart> {
  return requestJSON(fetcher, '/api/v1/connectors/nextcloud/flows', {
    ...(intent === 'link'
      ? mutation('POST', csrfToken)
      : { method: 'POST', headers: { 'Content-Type': 'application/json' } }),
    body: JSON.stringify({ intent })
  });
}

export async function pollNextcloudFlow(
  flowID: string,
  browserSecret: string,
  csrfToken = '',
  fetcher: Fetcher = fetch
): Promise<NextcloudPollResult> {
  return requestJSON(fetcher, `/api/v1/connectors/nextcloud/flows/${encodeURIComponent(flowID)}/poll`, {
    ...(csrfToken
      ? mutation('POST', csrfToken)
      : { method: 'POST', headers: { 'Content-Type': 'application/json' } }),
    body: JSON.stringify({ browser_secret: browserSecret })
  });
}

export async function cancelNextcloudFlow(
  flowID: string,
  browserSecret: string,
  csrfToken = '',
  fetcher: Fetcher = fetch
): Promise<void> {
  await requestJSON(fetcher, `/api/v1/connectors/nextcloud/flows/${encodeURIComponent(flowID)}`, {
    ...(csrfToken
      ? mutation('DELETE', csrfToken)
      : { method: 'DELETE', headers: { 'Content-Type': 'application/json' } }),
    body: JSON.stringify({ browser_secret: browserSecret }),
    keepalive: true
  });
}

export async function disconnectNextcloud(
  connectorID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<{ remote_cleanup_pending: boolean }> {
  return requestJSON(
    fetcher,
    `/api/v1/connectors/nextcloud/${encodeURIComponent(connectorID)}`,
    mutation('DELETE', csrfToken)
  );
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

let sending = () => () => {};

/**
 * Says what happens when the server does not know the session of a request any more. `action` is called with every request,
 * and what it returns when the server refuses that one.
 */
export function whenRefused(action: () => () => void) {
  sending = action;
}

/** Returns only answers that say yes. All others become an `APIError`. */
export async function request(fetcher: Fetcher, input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> {
  const refused = sending();
  const response = await fetcher(input, {
    credentials: 'same-origin',
    ...init,
    headers: { Accept: 'application/json', ...init.headers }
  });
  if (!response.ok) {
    let code = 'request_failed';
    let message = `Request failed (${response.status})`;
    let details: Record<string, unknown> = {};
    try {
      const { error, ...rest } = (await response.json()) as { error?: Record<string, unknown> };
      details = { ...rest, ...error };
      if (typeof error?.code === 'string') code = error.code;
      if (typeof error?.message === 'string') message = error.message;
    } catch {
      // Keep the bounded generic error for a non-JSON proxy response.
    }
    if (response.status === 401) refused();
    throw new APIError(message, response.status, code, details);
  }
  return response;
}

export async function requestJSON<T = unknown>(fetcher: Fetcher, input: RequestInfo | URL, init: RequestInit = {}): Promise<T> {
  const response = await request(fetcher, input, init);
  if (response.status === 204) return undefined as T;
  return (await response.json()) as T;
}
