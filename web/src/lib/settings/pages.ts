import type { AuthenticatedSession, PublicConfig } from '../auth';
import { t } from '../text';

type SettingsPage = { name: string; title: string; /** Starts a new group in the list. */ first?: boolean };

/** The settings that this person can open, in the order of the list. */
export function settingsPages(auth: AuthenticatedSession, config: PublicConfig): SettingsPage[] {
  const manages = auth.memberships.some(({ role }) => role === 'owner' || role === 'manager');
  const changes = auth.memberships.some(({ role }) => role !== 'viewer');
  const administrator = auth.user.system_role === 'admin';
  const page = (name: string, title: string, first = false) => ({ name, title, first });
  return [
    page('account', t.settings.account),
    ...(auth.user.programs ? [page('programs', t.settings.programs)] : []),
    ...(config.source_management_enabled || changes || administrator ? [page('progress', t.settings.progress, true)] : []),
    ...(config.source_management_enabled ? [page('folders', t.settings.folders)] : []),
    ...(manages ? [page('library', t.settings.library)] : []),
    ...(manages && config.taxonomy_tags_enabled ? [page('tags', t.settings.tags)] : []),
    ...(changes ? [page('descriptions', t.settings.descriptions)] : []),
    ...(administrator
      ? [
          page('accounts', t.settings.accounts, true),
          page('ai', t.settings.ai),
          page('nextcloud', t.settings.nextcloud),
          page('map', t.settings.map),
          page('importing', t.settings.importing),
          page('previews', t.settings.previews),
          page('faces', t.settings.faces),
          page('webhook', t.settings.webhook)
        ]
      : [])
  ];
}
