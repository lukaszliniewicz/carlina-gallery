import { describe, expect, it } from 'vitest';
import { appRoutes, library, session } from '../../test/fixtures';
import type { PublicConfig } from '../auth';
import { settingsPages } from './pages';

const config = {
  ...(appRoutes()['GET /api/v1/config/public'] as PublicConfig),
  source_management_enabled: true,
  taxonomy_tags_enabled: true
};
const names = (role: 'owner' | 'viewer', system_role: 'admin' | 'user') =>
  settingsPages(session({ user: { system_role }, memberships: [{ ...library, role }] }), config).map(({ name }) => name);

describe('list of settings', () => {
  it('shows each person what they may change', () => {
    expect(names('viewer', 'user')).toEqual(['account', 'progress', 'folders']);
    expect(names('owner', 'user')).toEqual(['account', 'progress', 'folders', 'library', 'tags', 'descriptions']);
    expect(settingsPages(session({ user: { programs: true } }), config).map(({ name }) => name).slice(0, 3)).toEqual(['account', 'programs', 'progress']);
    expect(names('viewer', 'admin')).toEqual([
      'account', 'progress', 'folders', 'accounts', 'ai', 'nextcloud', 'map', 'importing', 'previews', 'faces', 'webhook'
    ]);
  });
});
