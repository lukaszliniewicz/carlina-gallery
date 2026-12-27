import { normalizeCatalogSelector, type CatalogFilter, type CatalogSelector } from './catalog-query';

export type SystemRole = 'user' | 'admin';
export type UserState = 'active' | 'disabled';

export type User = {
  id: string;
  username?: string;
  display_name: string;
  email?: string;
  state: UserState;
  system_role: SystemRole;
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

export type DerivativeOutputFormat = 'jxl' | 'avif' | 'jpeg';
export type JPEGCompatibility = 'catalogue' | 'on_demand';
export type DerivativeQuality = 'balanced' | 'maximum';

export type RecommendedDerivativePolicySelection = {
  mode: 'recommended';
};

export type AdvancedDerivativePolicySelection = {
  mode: 'advanced';
  preferred_format: DerivativeOutputFormat;
  jpeg_compatibility: JPEGCompatibility;
  fallback_formats: DerivativeOutputFormat[];
  quality: DerivativeQuality;
};

export type DerivativePolicySelection =
  | RecommendedDerivativePolicySelection
  | AdvancedDerivativePolicySelection;

export type OnboardingLibraryPreview = {
  initial_automatic_outputs: 0;
  initial_generated_storage_bytes: 0;
  future_automatic_outputs_max: number;
  future_storage_estimate: 'media_required';
  future_duration_estimate: 'measurements_required';
};

export type OnboardingStatus = {
  ai_active: boolean;
  ai_skipped: boolean;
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

export type PublicConfig = {
  product_name: string;
  environment: string;
  authentication_enabled: boolean;
  nextcloud_linking_enabled: boolean;
  source_management_enabled: boolean;
  gallery_enabled: boolean;
  runtime_settings_enabled: boolean;
  browser_upload_enabled: boolean;
  capture_timezone_enabled: boolean;
  capture_date_correction_enabled: boolean;
  /** Optional until the schema-63 audited location-authority API is enabled. */
  location_authority_enabled?: boolean;
  capture_date_candidate_backfill_enabled: boolean;
  /** Optional until the schema-56 historical image-preparation API is enabled. */
  derivative_preparation_enabled?: boolean;
  taxonomy_tags_enabled: boolean;
  /** Optional for rolling compatibility; absent on pre-album servers. */
  albums_enabled?: boolean;
  /** Optional for rolling compatibility; absent/false keeps album reads on v1. */
  album_covers_enabled?: boolean;
  /** Optional for rolling compatibility; absent/false keeps album reads on v1/v2. */
  album_captions_enabled?: boolean;
  /** Optional for rolling compatibility; absent/false hides album reorder controls. */
  album_reorder_enabled?: boolean;
  /** Optional for rolling compatibility; absent means private preferences are unavailable. */
  preferences_enabled?: boolean;
  /** Optional until the persisted smart-album API is enabled on the server. */
  smart_albums_enabled?: boolean;
  /** Optional until collaborative library preference assertions are enabled. */
  library_preferences_enabled?: boolean;
  /** Optional until managed-original trash/restore is enabled. */
  source_mutation_enabled?: boolean;
  /** Optional until bounded Gallery bulk logical trash is enabled. */
  source_mutation_batches_enabled?: boolean;
  /** Optional until the metadata-only Trash view is enabled. */
  trash_view_enabled?: boolean;
  /** Optional until short-lived Places result Timelines are enabled. */
  places_results_enabled?: boolean;
  /** Optional until short-lived Search result Timelines are enabled. */
  search_results_enabled?: boolean;
  /** Optional until managed retention policy and hold projections are enabled. */
  retention_policy_enabled?: boolean;
  /** Optional until separately confirmed managed-original purge is enabled. */
  managed_purge_enabled?: boolean;
  /** Optional until schema-70 origin validation/settings is enabled. */
  nextcloud_origin_settings_enabled?: boolean;
  /** Optional until the administrator map-profile settings API is enabled. */
  map_profile_settings_enabled?: boolean;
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
    public readonly code: string
  ) {
    super(message);
    this.name = 'APIError';
  }
}

export async function getPublicConfig(fetcher: Fetcher = fetch): Promise<PublicConfig> {
  const payload = await requestJSON<unknown>(fetcher, '/api/v1/config/public');
  if (!isPublicConfig(payload)) throw new APIError('The public configuration is invalid.', 200, 'invalid_public_config');
  return {
    ...payload,
    taxonomy_tags_enabled: payload.taxonomy_tags_enabled === true,
    albums_enabled: payload.albums_enabled === true,
    album_covers_enabled: payload.album_covers_enabled === true,
    album_captions_enabled: payload.album_captions_enabled === true,
    album_reorder_enabled: payload.album_reorder_enabled === true,
    preferences_enabled: payload.preferences_enabled === true,
    smart_albums_enabled: payload.smart_albums_enabled === true,
    library_preferences_enabled: payload.library_preferences_enabled === true,
    source_mutation_enabled: payload.source_mutation_enabled === true,
    source_mutation_batches_enabled: payload.source_mutation_batches_enabled === true,
    derivative_preparation_enabled: payload.derivative_preparation_enabled === true,
    location_authority_enabled: payload.location_authority_enabled === true,
    trash_view_enabled: payload.trash_view_enabled === true,
    places_results_enabled: payload.places_results_enabled === true,
    search_results_enabled: payload.search_results_enabled === true,
    retention_policy_enabled: payload.retention_policy_enabled === true,
    managed_purge_enabled: payload.managed_purge_enabled === true,
    nextcloud_origin_settings_enabled: payload.nextcloud_origin_settings_enabled === true,
    map_profile_settings_enabled: payload.map_profile_settings_enabled === true
  };
}

export function isPublicConfig(value: unknown): value is PublicConfig {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return false;
  const candidate = value as Partial<PublicConfig>;
  const requiredBooleans: Array<keyof PublicConfig> = [
    'authentication_enabled', 'nextcloud_linking_enabled', 'source_management_enabled', 'gallery_enabled',
    'runtime_settings_enabled', 'browser_upload_enabled', 'capture_timezone_enabled',
    'capture_date_correction_enabled', 'capture_date_candidate_backfill_enabled'
  ];
  if (!requiredBooleans.every((key) => typeof candidate[key] === 'boolean')) return false;
  if (candidate.taxonomy_tags_enabled !== undefined && typeof candidate.taxonomy_tags_enabled !== 'boolean') return false;
  if (candidate.albums_enabled !== undefined && typeof candidate.albums_enabled !== 'boolean') return false;
  if (candidate.album_covers_enabled !== undefined && typeof candidate.album_covers_enabled !== 'boolean') return false;
  if (candidate.album_captions_enabled !== undefined && typeof candidate.album_captions_enabled !== 'boolean') return false;
  if (candidate.album_reorder_enabled !== undefined && typeof candidate.album_reorder_enabled !== 'boolean') return false;
  if (candidate.preferences_enabled !== undefined && typeof candidate.preferences_enabled !== 'boolean') return false;
  if (candidate.smart_albums_enabled !== undefined && typeof candidate.smart_albums_enabled !== 'boolean') return false;
  if (candidate.library_preferences_enabled !== undefined && typeof candidate.library_preferences_enabled !== 'boolean') return false;
  if (candidate.source_mutation_enabled !== undefined && typeof candidate.source_mutation_enabled !== 'boolean') return false;
  if (candidate.source_mutation_batches_enabled !== undefined && typeof candidate.source_mutation_batches_enabled !== 'boolean') return false;
  if (candidate.trash_view_enabled !== undefined && typeof candidate.trash_view_enabled !== 'boolean') return false;
  if (candidate.places_results_enabled !== undefined && typeof candidate.places_results_enabled !== 'boolean') return false;
  if (candidate.search_results_enabled !== undefined && typeof candidate.search_results_enabled !== 'boolean') return false;
  if (candidate.retention_policy_enabled !== undefined && typeof candidate.retention_policy_enabled !== 'boolean') return false;
  if (candidate.managed_purge_enabled !== undefined && typeof candidate.managed_purge_enabled !== 'boolean') return false;
  if (candidate.nextcloud_origin_settings_enabled !== undefined && typeof candidate.nextcloud_origin_settings_enabled !== 'boolean') return false;
  if (candidate.map_profile_settings_enabled !== undefined && typeof candidate.map_profile_settings_enabled !== 'boolean') return false;
  if (candidate.derivative_preparation_enabled !== undefined && typeof candidate.derivative_preparation_enabled !== 'boolean') return false;
  if (candidate.location_authority_enabled !== undefined && typeof candidate.location_authority_enabled !== 'boolean') return false;
  return typeof candidate.product_name === 'string' && typeof candidate.environment === 'string';
}

export async function getSession(fetcher: Fetcher = fetch): Promise<SessionState> {
  return requestJSON<SessionState>(fetcher, '/api/v1/auth/session');
}

/** A new gallery has no accounts, so nobody can sign in yet. */
export async function administratorNeeded(fetcher: Fetcher = fetch): Promise<boolean> {
  const setup = await requestJSON<{ administrator_needed?: unknown }>(fetcher, '/api/v1/setup');
  return setup.administrator_needed === true;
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

// Session memberships are already restricted to active records by the server.
// This is only a quiet client pre-gate; the status endpoint still verifies that
// the owner was the creating owner of the fixed initial library.
export function canContinueInitialLibraryAIOnboarding(session: AuthenticatedSession): boolean {
  return (
    session.user.system_role === 'admin' &&
    session.memberships.some(
      (membership) => membership.library_key === 'photos' && membership.role === 'owner'
    )
  );
}

export function canCreateInitialLibrary(session: AuthenticatedSession): boolean {
  return session.user.system_role === 'admin' && session.memberships.length === 0;
}

export async function createInitialLibrary(
  name: string,
  derivativePolicy: DerivativePolicySelection,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<CreateInitialLibraryResult> {
  return requestJSON<CreateInitialLibraryResult>(fetcher, '/api/v1/onboarding/library', {
    ...mutation('POST', csrfToken),
    body: JSON.stringify({ name, derivative_policy: derivativePolicy })
  });
}

export async function getOnboardingLibraryPreview(
  derivativePolicy: DerivativePolicySelection,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<OnboardingLibraryPreview> {
  const payload = await requestJSON<unknown>(fetcher, '/api/v1/onboarding/library/preview', {
    method: 'POST',
    cache: 'no-store',
    signal,
    headers: {
      'Content-Type': 'application/json',
      'X-CSRF-Token': csrfToken
    },
    body: JSON.stringify({ derivative_policy: derivativePolicy })
  });
  if (!isOnboardingLibraryPreview(payload)) {
    throw new APIError('The onboarding preview is invalid.', 200, 'invalid_onboarding_library_preview');
  }
  return payload;
}

export function isOnboardingLibraryPreview(value: unknown): value is OnboardingLibraryPreview {
  if (!isRecord(value)) return false;
  const keys = [
    'initial_automatic_outputs',
    'initial_generated_storage_bytes',
    'future_automatic_outputs_max',
    'future_storage_estimate',
    'future_duration_estimate'
  ];
  if (Object.keys(value).length !== keys.length || keys.some((key) => !Object.hasOwn(value, key))) {
    return false;
  }
  return (
    value.initial_automatic_outputs === 0 &&
    value.initial_generated_storage_bytes === 0 &&
    // V3 policy activation alone schedules nothing; background preparation
    // and visible requests own their work independently.
    value.future_automatic_outputs_max === 0 &&
    value.future_storage_estimate === 'media_required' &&
    value.future_duration_estimate === 'measurements_required'
  );
}

export function onboardingLibraryPreviewErrorMessage(error: unknown): string {
  if (error instanceof APIError) {
    if (error.status === 401) return 'Your session has expired. Sign in again, then continue library setup.';
    if (error.status === 403) return 'Your account cannot preview this library policy.';
    if (error.status === 503) return 'Preview temporarily unavailable; you can still create the library.';
  }
  return 'Preview temporarily unavailable; you can still create the library.';
}

export async function getOnboardingStatus(fetcher: Fetcher = fetch): Promise<OnboardingStatus> {
  return requestJSON<OnboardingStatus>(fetcher, '/api/v1/onboarding/status');
}

export async function skipOptionalAIOnboarding(
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<OnboardingStatus> {
  return requestJSON<OnboardingStatus>(fetcher, '/api/v1/onboarding/ai/skip', {
    ...mutation('POST', csrfToken),
    body: JSON.stringify({})
  });
}

export function optionalAIOnboardingErrorMessage(error: unknown): string {
  if (!(error instanceof APIError)) {
    return 'Optional AI setup could not be updated. Please try again.';
  }
  if (error.status === 401) return 'Your session has expired. Sign in again, then continue AI setup.';
  if (error.status === 403) return 'Your account cannot manage optional AI setup.';
  if (error.status === 503) return 'Optional AI setup is temporarily unavailable. Please try again shortly.';
  return 'Optional AI setup could not be updated. Please try again.';
}

export function initialLibraryErrorMessage(error: unknown): string {
  if (!(error instanceof APIError)) {
    return 'The library could not be created. Please try again.';
  }
  if (error.status === 400) return error.message || 'Enter a library name between 1 and 200 characters.';
  if (error.status === 401) return 'Your session has expired. Sign in again, then create your library.';
  if (error.status === 403) return 'Your account cannot create the first library. Ask an administrator for access.';
  if (error.status === 409) {
    return 'Another administrator may have created the first library. Refresh this session to check your access.';
  }
  if (error.status === 503) return 'Library setup is temporarily unavailable. Please try again shortly.';
  return 'The library could not be created. Please try again.';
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

export async function setMembership(
  libraryID: string,
  userID: string,
  role: Membership['role'],
  locationPrecision: Membership['location_precision'],
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<Membership> {
  return requestJSON(
    fetcher,
    `/api/v1/admin/libraries/${encodeURIComponent(libraryID)}/members/${encodeURIComponent(userID)}`,
    {
      ...mutation('PUT', csrfToken),
      body: JSON.stringify({ role, location_precision: locationPrecision })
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

export async function issueMapFilter(
  libraryIDs: string[],
  selector: CatalogSelector | CatalogFilter,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<{ filter_token: string; expires_at: string }> {
  const normalizedSelector = 'version' in selector && (selector.version === 7 || selector.version === 8 || selector.version === 9) &&
    ('scalar' in selector || 'expression' in selector)
    ? selector
    : (() => {
      const normalized = normalizeCatalogSelector(selector as CatalogFilter);
      if ('error' in normalized) throw new APIError('The map filter is invalid.', 400, 'invalid_identity_request');
      return normalized.selector;
    })();
  return requestJSON(fetcher, '/api/v1/maps/filter', {
    ...mutation('POST', csrfToken),
    body: JSON.stringify({ library_ids: libraryIDs, selector: normalizedSelector }),
    signal
  });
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

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

export async function requestJSON<T = unknown>(
  fetcher: Fetcher,
  input: RequestInfo | URL,
  init: RequestInit = {}
): Promise<T> {
  const response = await fetcher(input, {
    credentials: 'same-origin',
    ...init,
    headers: { Accept: 'application/json', ...init.headers }
  });
  if (!response.ok) {
    let code = 'request_failed';
    let message = `Request failed (${response.status})`;
    try {
      const payload = (await response.json()) as {
        error?: { code?: unknown; message?: unknown };
      };
      if (typeof payload.error?.code === 'string') code = payload.error.code;
      if (typeof payload.error?.message === 'string') message = payload.error.message;
    } catch {
      // Keep the bounded generic error for a non-JSON proxy response.
    }
    throw new APIError(message, response.status, code);
  }
  if (response.status === 204) return undefined as T;
  return (await response.json()) as T;
}
