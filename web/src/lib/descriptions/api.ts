import type { Photo, Selection } from '../photos/api';
import type { Which } from '../photos/changes';
import { ask } from '../request';

/** What a model writes about a photo. */
export const details = ['caption', 'tags', 'text', 'landmarks'] as const;
export type Detail = (typeof details)[number];

/** What a model is told besides the picture. */
export const facts = ['date', 'place', 'folder', 'tags'] as const;
export type Fact = (typeof facts)[number];

/** Connected programs take photos themselves. To a provider, the gallery sends them. */
export type By = 'programs' | { provider: string; model: string };

export type Order = {
  name: string;
  selection: Selection;
  details: Detail[];
  writer: By;
  language: string;
  instructions?: string;
  /** Photos that do not meet it are left out. */
  condition?: string;
  facts: Fact[];
  size: 'medium' | 'large';
  /** So many first, and the others when somebody has looked at them */
  trial: number | null;
  /** Also photos that come later */
  live: boolean;
  /** Also what is there already */
  again: boolean;
};

export type Entry = Order & {
  id: string;
  state: 'running' | 'paused' | 'waiting' | 'finished';
  photos: number;
  done: number;
  skipped: number;
  failed: number;
  working: { model: string; program?: string; photos: number }[];
  last?: { at: string; model: string };
  minutes_left?: number;
  problem?: { code: 'no_answer' | 'refused' | 'not_allowed' | 'limit'; since: string };
  by: { id: string; name: string };
  may: { change: boolean };
};

/** The trial is over, and the other photos wait until somebody has looked at its results. */
export function isTried({ trial, photos, done, skipped, failed }: Entry) {
  const over = done + skipped + failed;
  return trial !== null && over >= trial && over < photos;
}

export type Provider = { provider: string; name: string; models: string[]; allowed: Record<string, boolean> };

export type Queue = { entries: Entry[]; writers: Provider[] };

export type Result = {
  photo: Photo;
  state: 'done' | 'skipped' | 'failed';
  reason?: string;
  caption?: string;
  tags: { id: string; name: string }[];
  /** Tags that are not on the list */
  proposed: string[];
  text?: string;
  landmarks: string[];
  model?: string;
  at?: string;
};

export type Proposal = { name: string; photos: number; samples: Photo[] };

const at = '/api/v1/queue';
const one = (id: string) => `${at}/${encodeURIComponent(id)}`;

export const queue = (signal?: AbortSignal) => ask<Queue>(at, { signal });

/** How many photos an order means, and how many of them have everything already. Nothing happens yet. */
export const estimate = (order: Order, signal?: AbortSignal) =>
  ask<{ photos: number; finished: number; samples: Photo[] }>(at, { method: 'POST', body: order, signal });

/** Refused if the number of photos is another one by now. */
export const start = (order: Order, expected: number) => ask<Entry>(at, { method: 'POST', body: { ...order, expected } });

export const change = (id: string, what: { state?: 'running' | 'paused'; trial?: null; place?: 'first' | 'last' }) =>
  ask<Entry>(one(id), { method: 'PATCH', body: what });

export const remove = (id: string, results: 'keep' | 'discard') => ask<void>(`${one(id)}?results=${results}`, { method: 'DELETE' });

export const results = (id: string, state: Result['state'], after?: string, signal?: AbortSignal) =>
  ask<{ photos: Result[]; next?: string }>(`${one(id)}/photos?${new URLSearchParams({ state, ...(after && { after }) })}`, { signal });

export const retry = (id: string) => ask<Entry>(`${one(id)}/retry`, { method: 'POST', body: {} });

export const proposals = async (signal?: AbortSignal) => (await ask<{ tags: Proposal[] }>(`${at}/tags`, { signal })).tags;

/** Makes a tag of it, gives the photos a tag that there is, or forgets it. */
export const settle = (name: string, as: 'new' | 'ignore' | { tag: string }) => ask<void>(`${at}/tags`, { method: 'POST', body: { name, as } });

export const selectionOf = (which: Which): Selection => ('photos' in which ? { photos: which.photos } : which.selection);
