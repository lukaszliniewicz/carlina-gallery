import { ask } from '../request';
import { t } from '../text';

/** Whether a provider may have the photos of one source. The uploaded photos of a library have an empty `source_id`. */
export type Approval = { source_id: string; allowed: boolean; outdated: boolean; yours: boolean };

/** A provider outside the gallery that can describe photos. With `looks_again`, it only looks more closely at the results of a search. */
export type Outsider = { provider: string; name: string; looks_again?: boolean; approvals: Approval[] };

type Source = { source_binding_id: string; kind: string; root_label?: string; connector_display_name?: string; root_path?: string };

const at = (library: string) => `/api/v1/libraries/${encodeURIComponent(library)}/consents`;

export const outsiders = async (library: string) => (await ask<{ providers: Outsider[] }>(at(library))).providers;

export const allow = async (library: string, provider: string, allowed: { uploaded: boolean; source_ids: string[] }) =>
  (await ask<{ providers: Outsider[] }>(`${at(library)}/${encodeURIComponent(provider)}`, { method: 'PUT', body: allowed })).providers;

function nameOf(source: Source) {
  if (source.kind === 'local_readonly') return source.root_label || t.approvals.serverFolder;
  const folder = source.root_path?.split('/').filter(Boolean).at(-1);
  return t.approvals.accountFolder(source.connector_display_name || 'Nextcloud', folder);
}

/** What the sources that this person sees are called, by their IDs */
export async function sourceNames(): Promise<Record<string, string>> {
  const { sources } = await ask<{ sources: Source[] }>('/api/v1/sources');
  return Object.fromEntries(sources.map((source) => [source.source_binding_id, nameOf(source)]));
}
