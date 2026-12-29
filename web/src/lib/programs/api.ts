import type { Photo } from '../photos/api';
import type { Change, Outcome } from '../photos/changes';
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

/** Something that a program has changed. */
export type Deed = {
  id: string;
  at: string;
  program: { id: string; name: string };
  photos: number;
  refused: number;
  sample: Photo[];
  undo: 'possible' | 'done' | 'impossible';
} & (
  | { about: 'photos'; change: Change; /** Of the albums and tags in the change */ names: Record<string, string> }
  | { about: 'album' | 'tag' | 'file' | 'description' | 'person'; change: { what: 'created' | 'changed' | 'deleted' | 'ignored'; /** Empty for people who have none */ name: string } }
  | { about: 'setting'; change: { of: SettingKind; what: 'created' | 'changed' | 'deleted'; name: string } }
);

export const deeds = (before?: string, signal?: AbortSignal) =>
  ask<{ changes: Deed[]; next?: string }>(`/api/v1/changes${before ? `?before=${encodeURIComponent(before)}` : ''}`, { signal });

export const takeBack = (id: string) => ask<Outcome>(`/api/v1/changes/${encodeURIComponent(id)}/undo`, { method: 'POST', body: {} });
