import type { Photo } from '../photos/api';
import type { Change } from '../photos/changes';
import { ask } from '../request';

/** What a program may do. The server checks each of them with every request. */
export const scopes = [
  'view', 'pictures', 'originals', 'organise', 'correct', 'files', 'taglist', 'describe', 'queue', 'import.read', 'import', 'admin.read', 'admin'
] as const;
export type Scope = (typeof scopes)[number];

/** An assistant or another program that works with the gallery in the name of a person. */
export type Program = {
  id: string;
  name: string;
  scopes: Scope[];
  /** What it said about itself, for example "claude-code 2.3" */
  client?: string;
  used?: string;
  created: string;
  ends: string;
};

export const programs = async (signal?: AbortSignal) => (await ask<{ programs: Program[] }>('/api/v1/account/programs', { signal })).programs;

/** The answer has the key, which nobody can see again. */
export const connect = (program: { name: string; scopes: Scope[]; days: number }) =>
  ask<Program & { key: string }>('/api/v1/account/programs', { method: 'POST', body: program });

export const disconnect = (id: string) => ask<void>(`/api/v1/account/programs/${encodeURIComponent(id)}`, { method: 'DELETE' });

type SettingKind =
  | 'folder' | 'rules' | 'importing' | 'previews' | 'faces' | 'map' | 'nextcloud' | 'search_model' | 'library' | 'time_zone' | 'search' | 'member';

/** An entry of the log. */
export type Deed = {
  id: string;
  at: string;
  /** The one that did it in the name of the person */
  program?: { id: string; name: string };
  photos: number;
  refused: number;
  sample: Photo[];
  undo: 'possible' | 'done' | 'impossible';
} & (
  | { about: 'photos'; change: Change; /** Of the albums and tags in the change */ names: Record<string, string> }
  | { about: 'album' | 'tag' | 'file' | 'description' | 'person'; change: { what: 'created' | 'changed' | 'deleted' | 'ignored'; /** Empty for people who have none */ name: string } }
  /** `to` is the new name, or for a folder that has moved the name of the one above. That one can have a `new_name` as well. */
  | { about: 'folder'; change: { what: 'created' | 'renamed' | 'moved' | 'trashed'; name: string; to?: string; new_name?: string } }
  | { about: 'setting'; change: { of: SettingKind; what: 'created' | 'changed' | 'deleted'; name: string } }
);

/** What programs have done in the name of the person, or with `files` what has happened to files and folders. */
export function deeds({ files, before }: { files: boolean; before?: string }) {
  const query = new URLSearchParams({ ...(files && { files: 'true' }), ...(before && { before }) });
  return ask<{ changes: Deed[]; next?: string }>(`/api/v1/changes${query.size ? `?${query}` : ''}`);
}
