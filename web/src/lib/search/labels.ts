import { boxOf, selectionIn } from '../map/api';
import type { Selection } from '../photos/api';
import type { Suggestion } from '../photos/changes';
import { dayTitle, monthName } from '../photos/dates';
import { ask } from '../request';
import { t } from '../text';
import type { IconName } from '../ui/Icon.svelte';

/** One condition as it stands in the address of a page: `tag=…`, `taken=2024-07`, `is=raw`. */
export type Condition = [kind: Kind, value: string];

/** What nobody would find by typing what they look for. Their names are in the texts. */
const named = {
  raw: { type: 'raw' },
  'four-stars': { rating: { min: 4 } },
  'five-stars': { rating: { min: 5 } },
  'no-place': { not: { located: true } },
  get recent() {
    return { added: { from: new Date(Date.now() - 30 * 86_400_000).toISOString().slice(0, 10) } };
  }
} satisfies Record<string, Selection>;

export type Named = keyof typeof named;
export const names = Object.keys(named) as Named[];

/** More photos than this fit so badly that nobody wants to see them. */
const best = 500;

const selections = {
  place: (value) => ({ place: Number(value) }),
  area: (value) => selectionIn(boxOf(value)!),
  tag: (value) => ({ tag: value }),
  taken: (value) => ({ taken: value }),
  /** The day on which the gallery got it, in UTC */
  added: (value) => ({ added: value }),
  camera: (value) => ({ camera: value }),
  uploader: (value) => ({ uploader: value }),
  folder: (value) => ({ folder: value, subfolders: true }),
  words: (value) => ({ words: value }),
  /** What a photo shows, in the words of a person */
  meaning: (value) => ({ meaning: value, best }),
  /** What looks like another photo */
  like: (value) => ({ like: value, best }),
  is: (value) => named[value as Named]
} satisfies Record<string, (value: string) => Selection>;

export type Kind = keyof typeof selections;

const isKind = (name: string): name is Kind => Object.hasOwn(selections, name);

export const icons: Record<Kind, IconName> = {
  place: 'place', area: 'place', tag: 'tag', taken: 'date', added: 'date', camera: 'camera', uploader: 'person', folder: 'folder', words: 'search', meaning: 'photos', like: 'photos', is: 'photos'
};

const valid = (kind: Kind, value: string) =>
  kind === 'is' ? Object.hasOwn(named, value) : kind === 'area' ? !!boxOf(value) : kind === 'place' ? /^\d+$/.test(value) : true;

/** The conditions in an address, in its order. */
export const conditionsIn = (search: string): Condition[] =>
  [...new URLSearchParams(search)].filter((pair): pair is Condition => isKind(pair[0]) && valid(pair[0], pair[1]));

export const selectionOf = ([kind, value]: Condition): Selection => selections[kind](value);

/** The condition that a suggestion stands for. Albums have pages of their own, so they are none. */
export function conditionOf(selection: Selection): Condition | undefined {
  const kind = Object.keys(selection).find(isKind);
  return kind && kind !== 'is' ? [kind, String(selection[kind])] : undefined;
}

/** `album` is the one for which photos are being chosen. */
export function addressOf(path: string, conditions: Condition[], album?: string | null): string {
  const query = new URLSearchParams([...(album ? [['for', album]] : []), ...conditions]);
  return query.size ? `${path}?${query}` : path;
}

const key = (condition: Condition) => condition.join('=');
/** Names that the server has said once, so that a chosen suggestion does not have to be asked for again. */
const known = new Map<string, string>();

export function remember({ condition, label }: Pick<Suggestion, 'condition' | 'label'>) {
  const found = conditionOf(condition);
  if (found) known.set(key(found), label);
}

/** What a label says, if that is known without asking. */
export function nameOf([kind, value]: Condition): string | undefined {
  if (kind === 'is') return t.search.named[value as Named];
  if (kind === 'area') return t.search.area;
  if (kind === 'like') return t.search.similar;
  if (kind === 'meaning') return t.search.showing(value);
  if (kind === 'words') return t.search.quoted(value);
  if (kind === 'camera') return value;
  if (kind === 'added' && /^\d{4}-\d\d-\d\d$/.test(value)) return t.search.addedOn(dayTitle(value, true));
  if (kind === 'taken' && /^\d{4}(-\d\d){0,2}$/.test(value)) {
    return value.length === 4 ? value : value.length === 7 ? monthName(value) : dayTitle(value, true);
  }
  const name = known.get(key([kind, value]));
  return name && kind === 'uploader' ? t.search.addedBy(name) : name;
}

/** Asks for the names that are missing. A thing that is gone or hidden stays without one. */
export async function learnNames(conditions: Condition[], signal?: AbortSignal) {
  const missing = conditions.filter((condition) => !nameOf(condition));
  if (!missing.length) return;
  const query = new URLSearchParams({ selection: JSON.stringify({ all: missing.map(selectionOf) }) });
  const { labels } = await ask<{ labels: { label?: string; condition: Selection }[] }>(`/api/v1/photos/labels?${query}`, { signal });
  for (const { label, condition } of labels) if (label) remember({ label, condition });
}
