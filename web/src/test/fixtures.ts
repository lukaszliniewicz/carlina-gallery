import type { AuthenticatedSession, Membership, PublicConfig, User } from '../lib/auth';
import { monthOfPhotos, summary } from './photos';

export const uuid = (n: number) => `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`;

const now = '2026-08-04T12:00:00Z';

export function user(n: number, name: string, extra: Partial<User> = {}): User {
  return {
    id: uuid(n),
    username: name.toLowerCase(),
    display_name: name,
    state: 'active',
    system_role: 'user',
    created_at: now,
    updated_at: now,
    ...extra
  };
}

export const library: Membership = {
  library_id: uuid(100),
  library_key: 'photos',
  library_name: 'My photos',
  role: 'owner',
  location_precision: 'exact',
  revision: 1
};

export function session(
  extra: { user?: Partial<User>; memberships?: Membership[] } = {}
): AuthenticatedSession {
  const person = user(1, 'Ada', { system_role: 'admin', ...extra.user });
  return {
    authenticated: true,
    user: person,
    session: {
      id: uuid(2),
      user: person,
      created_at: now,
      last_seen_at: now,
      idle_expires_at: now,
      absolute_expires_at: now
    },
    memberships: extra.memberships ?? [library],
    csrf_token: 'test-csrf-token'
  };
}

export const config: PublicConfig = {
  nextcloud_linking_enabled: false,
  source_management_enabled: false,
  browser_upload_enabled: false,
  taxonomy_tags_enabled: false,
  search_results_enabled: false
};

/** What the whole application asks for while it opens and shows the timeline. */
export function appRoutes(
  options: { session?: AuthenticatedSession; config?: Partial<PublicConfig> } = {}
) {
  const photos = monthOfPhotos('2024-07', 10);
  return {
    'GET /api/v1/health/ready': { status: 'ready', checks: [] },
    'GET /api/v1/config/public': { ...config, ...options.config },
    'GET /api/v1/auth/session': options.session ?? session(),
    'GET /api/v1/setup': { administrator_needed: false, closed: false },
    'GET /api/v1/photos/months': { months: [summary('2024-07', photos)], undated: { photos: 0, width: 0 } },
    'GET /api/v1/photos': { photos, next: null },
    'POST /api/v1/previews/requests': { photos: [] },
    // Nothing is left to offer to whoever runs the gallery.
    [`GET /api/v1/libraries/${library.library_id}/search`]: { enabled: true, paused: false, models: [] },
    'GET /api/v1/admin/settings/previews/choices': { photos: 5000, ready: 5000, measured: true, free_bytes: 1e12, choices: [] },
    'GET /api/v1/admin/settings/faces': { enabled: true },
    'GET /api/v1/admin/users': { users: [user(1, 'Ada'), user(2, 'Ben')] }
  };
}
