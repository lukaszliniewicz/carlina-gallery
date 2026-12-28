import type { AuthenticatedSession, Membership, PublicConfig, User } from '../lib/auth';
import type { TimelineItem } from '../lib/gallery';
import { status } from './fake-server';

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

export function photo(n: number, filename = `photo-${n}.jpg`): TimelineItem {
  return {
    asset_id: uuid(1000 + n),
    revision_id: uuid(2000 + n),
    library_id: library.library_id,
    library_name: library.library_name,
    filename,
    width: 1200,
    height: 800,
    created_at: now,
    date_basis: 'import',
    previews: {}
  };
}

/** The answer of the server with these photos and no more. */
export function timeline(...items: TimelineItem[]) {
  return {
    photos: items.map((item) => ({
      id: item.asset_id,
      version: item.revision_id,
      library: item.library_id,
      name: item.filename,
      kind: 'photo',
      width: item.width,
      height: item.height,
      taken: item.captured_local ?? null,
      offset: item.capture_offset_minutes ?? null,
      day_only: item.capture_precision === 'day',
      added: item.created_at,
      favourite: false,
      previews: item.previews
    })),
    next: null,
    previous: null
  };
}

const config: PublicConfig = {
  product_name: 'Carlina Gallery',
  environment: 'test',
  authentication_enabled: true,
  nextcloud_linking_enabled: false,
  source_management_enabled: false,
  gallery_enabled: true,
  browser_upload_enabled: false,
  capture_date_correction_enabled: false,
  taxonomy_tags_enabled: false
};

/** What the whole application asks for while it opens and shows the timeline. */
export function appRoutes(
  options: { session?: AuthenticatedSession; config?: Partial<PublicConfig>; photos?: TimelineItem[] } = {}
) {
  return {
    'GET /api/v1/health/ready': { status: 'ready', checks: [] },
    'GET /api/v1/config/public': { ...config, ...options.config },
    'GET /api/v1/auth/session': options.session ?? session(),
    'GET /api/v1/setup': { administrator_needed: false },
    'GET /api/v1/preferences/photo-surface': {
      generation: 0,
      layout: 'mosaic',
      thumbnail_size: 'comfortable',
      show_details: true
    },
    'GET /api/v1/photos': timeline(...(options.photos ?? [photo(1), photo(2)]))
  };
}

/** What the viewer asks for about one photo, whichever screen opened it. */
export function viewerRoutes(item: TimelineItem) {
  return {
    // No automatic description of the photo yet.
    [`GET /api/v1/gallery/assets/${item.asset_id}/analysis`]: status(404),
    'POST /api/v1/previews/requests': { photos: [] }
  };
}
