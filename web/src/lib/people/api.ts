import { ask } from '../request';

/** One face in one photo, with a cut-out of it. */
export type Face = { id: string; photo: string; picture: string };

/** Somebody with faces. Without a name, it is a group of faces that the gallery takes for the same person. */
export type Person = {
  id: string;
  library: string;
  name: string;
  cover?: Face;
  /** Those that whoever asks may see */
  photos: number;
  /** Faces that nobody has confirmed */
  unsure: number;
  hidden: boolean;
};

/** The most typical faces come first. */
export type Group = Person & { sample: Face[] };

/** Two that could be the same person */
export type Doubt = { id: string; one: Group; other: Group };

export type People = {
  people: Person[];
  /** The largest, for those who may name them */
  groups: Group[];
  /** How many groups have fewer than three faces */
  small: number;
  hidden: number;
  doubts: Doubt[];
};

/** The number of a step that can be undone. */
export type Done = { undo: string };

const address = (id: string) => `/api/v1/people/${encodeURIComponent(id)}`;

export const everybody = (signal?: AbortSignal) => ask<People>('/api/v1/people', { signal });

/** Groups with only one or two faces, or whatever somebody has hidden. */
export async function others(which: 'small' | 'hidden', after?: string, signal?: AbortSignal) {
  const query = new URLSearchParams({ which, ...(after ? { after } : {}) });
  return ask<{ groups: Group[]; next?: string }>(`/api/v1/people/others?${query}`, { signal });
}

export const personOf = (id: string, signal?: AbortSignal) => ask<Group>(address(id), { signal });

/** Faces that nobody has confirmed, the least certain first. */
export const unsure = async (id: string, limit: number, signal?: AbortSignal) =>
  (await ask<{ faces: Face[] }>(`${address(id)}/faces?${new URLSearchParams({ unsure: 'true', limit: String(limit) })}`, { signal })).faces;

/** Faces that somebody has looked at: those of this person, and those of somebody else */
export type Seen = { are?: string[]; are_not?: string[] };

/** `cover` is a photo. */
export const change = (id: string, what: { name?: string; hidden?: boolean; cover?: string } & Seen) =>
  ask<Done>(address(id), { method: 'PATCH', body: what });

/** Everything goes to the other one. */
export const join = (id: string, person: string, seen: Seen = {}) =>
  ask<Done>(`${address(id)}/join`, { method: 'POST', body: { person, ...seen } });

/** `not_in` are photos. */
export const sort = (id: string, what: Seen & { not_in?: string[] }) =>
  ask<Done>(`${address(id)}/faces`, { method: 'POST', body: what });

export const decide = (doubt: string, same: boolean) =>
  ask<Done>(`/api/v1/people/doubts/${encodeURIComponent(doubt)}`, { method: 'POST', body: { same } });

export const takeBack = (undo: string) => ask<void>(`/api/v1/people/undo/${encodeURIComponent(undo)}`, { method: 'POST' });
