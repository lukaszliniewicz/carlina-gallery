import { ask } from '../request';

/** One face in one photo, with a cut-out of it. That of a face that somebody has marked takes a moment. */
export type Face = { id: string; photo: string; picture?: string };

/** A part of a photo, in shares of its width and height */
export type Area = { x: number; y: number; width: number; height: number };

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
export type Doubt = {
  id: string; one: Group; other: Group;
  /** What an assistant says that has asked */
  reason?: string;
};

/** Somebody who may be the same person as another one. `first` and `last` are the days of their photos, and `places` the towns with the most. */
export type Alike = Group & { first?: string; last?: string; places?: string[] };

export type People = {
  people: Person[];
  /** The largest, for those who may name them */
  groups: Group[];
  /** How many groups have fewer than three faces */
  small: number;
  hidden: number;
  doubts: Doubt[];
  /** Photos in which the gallery has not looked for faces yet */
  unsearched?: number;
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

/** The most alike come first. */
export const mayBe = (id: string, signal?: AbortSignal) => ask<{ people: Alike[] }>(`${address(id)}/alike`, { signal });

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

/** They are all the same person. Without `stays`, that is whoever has a name, or else the one with the most photos. */
export const unite = (people: string[], who: { stays?: string; name?: string } = {}) =>
  ask<Done>('/api/v1/people/join', { method: 'POST', body: { people, ...who } });

/** `not_in` are photos. */
export const sort = (id: string, what: Seen & { not_in?: string[] }) =>
  ask<Done>(`${address(id)}/faces`, { method: 'POST', body: what });

/** A name that is there already means the same person, and another one somebody new. */
export type Who = { name: string } | { person: string };

/** Somebody whose face the gallery has not found in a photo. */
export const mark = (photo: string, area: Area, who: Who) =>
  ask<Done>(`/api/v1/photos/${encodeURIComponent(photo)}/faces`, { method: 'POST', body: { area, ...who } });

/** Faces that are somebody else than the gallery or a person has said */
export const give = (faces: string[], who: Who) => ask<Done>('/api/v1/people/faces', { method: 'POST', body: { faces, ...who } });

/** The most photos to which somebody can be added at once */
export const mostPhotos = 1000;

/** Somebody who is in photos without a face to see. Where the person is already, nothing changes. */
export const addTo = (photos: string[], who: Who) => ask<Done>('/api/v1/people/photos', { method: 'POST', body: { photos, ...who } });

export const unmark = (face: string) => ask<Done>(`/api/v1/faces/${encodeURIComponent(face)}`, { method: 'DELETE' });

export const decide = (doubt: string, same: boolean) =>
  ask<Done>(`/api/v1/people/doubts/${encodeURIComponent(doubt)}`, { method: 'POST', body: { same } });

export const takeBack = (undo: string) => ask<void>(`/api/v1/people/undo/${encodeURIComponent(undo)}`, { method: 'POST' });
