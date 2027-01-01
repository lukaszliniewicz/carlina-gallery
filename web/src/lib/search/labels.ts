import { boxOf, selectionIn } from '../map/api';
import type { Selection } from '../photos/api';
import type { Suggestion } from '../photos/changes';
import { dayTitle, monthName, moved, period } from '../photos/dates';
import { countryName } from '../photos/places-by-hand';
import { ask } from '../request';
import { session } from '../session.svelte';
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
  country: (value) => ({ country: value }),
  area: (value) => selectionIn(boxOf(value)!),
  tag: (value) => ({ tag: value }),
  /** Somebody whose face is in the photo */
  person: (value) => ({ person: value }),
  taken: (value) => ({ taken: value }),
  /** The day on which the gallery got it, in UTC */
  added: (value) => ({ added: value }),
  camera: (value) => ({ camera: value }),
  uploader: (value) => ({ uploader: value }),
  folder: (value) => ({ folder: value, subfolders: true }),
  library: (value) => ({ library: value }),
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
  place: 'place', country: 'place', area: 'place', tag: 'tag', person: 'people', taken: 'date', added: 'date', camera: 'camera', uploader: 'person', folder: 'folder', library: 'photos', words: 'search', meaning: 'photos', like: 'photos', is: 'photos'
};

/** A year, a month or a day that is in the calendar. The server knows what else can be a time. */
function inCalendar(value: string) {
  if (!/^\d{4}(-\d\d){0,2}$/.test(value)) return true;
  const day = `${value}-01-01`.slice(0, 10);
  const time = Date.parse(`${day}T00:00:00Z`);
  return !Number.isNaN(time) && new Date(time).toISOString().startsWith(day);
}

const valid = (kind: Kind, value: string) =>
  kind === 'taken' || kind === 'added' ? inCalendar(value) : kind === 'is' ? Object.hasOwn(named, value) : kind === 'area' ? !!boxOf(value) : kind === 'place' ? /^\d+$/.test(value) : kind === 'country' ? /^[A-Z]{2}$/.test(value) : true;

/** The conditions in an address, in its order, and each of them once. */
export const conditionsIn = (search: string): Condition[] =>
  [...new URLSearchParams(search)].filter((pair, index, all): pair is Condition =>
    isKind(pair[0]) && valid(pair[0], pair[1]) && index === all.findIndex((other) => String(other) === String(pair)));

export const selectionOf = ([kind, value]: Condition): Selection => selections[kind](value);

/** A photo has only one of each of these, so two labels of the same kind mean one or the other. */
const single: Partial<Record<Kind, string>> = {
  place: 'place', country: 'place', taken: 'taken', added: 'added', camera: 'camera', uploader: 'uploader', folder: 'folder', library: 'library'
};

/** Within a group, one of the conditions is enough. */
export const groupsOf = (conditions: Condition[]): Condition[][] =>
  Object.values(Object.groupBy(conditions, ([kind], index) => single[kind] ?? `${kind} ${index}`)).map((group) => group!);

export const selectionsOf = (conditions: Condition[]): Selection[] =>
  groupsOf(conditions).map((group) => (group.length > 1 ? { any: group.map(selectionOf) } : selectionOf(group[0])));

/** The condition that a suggestion stands for. Albums have pages of their own, so they are none. */
export function conditionOf(selection: Selection): Condition | undefined {
  const kind = Object.keys(selection).find(isKind);
  const value = kind && selection[kind];
  // A period or a part of the map has several values. No address says these in this way.
  return kind && kind !== 'is' && (typeof value === 'string' || typeof value === 'number') ? [kind, String(value)] : undefined;
}

/** The order of the photos that fit some words, if it is not the usual one with the best first. */
export type Order = 'newest' | 'oldest';

/** Whether these photos can be in another order: among those that show two things, nobody can say which fit. */
export const mayOrder = (conditions: Condition[]) =>
  conditions.filter(([kind]) => kind === 'meaning' || kind === 'like').map(([kind]) => kind).join() === 'meaning';

export function orderIn(search: string): Order | undefined {
  const order = new URLSearchParams(search).get('order');
  return (order === 'newest' || order === 'oldest') && mayOrder(conditionsIn(search)) ? order : undefined;
}

/** `album` is the one for which photos are being chosen. */
export function addressOf(path: string, conditions: Condition[], album?: string | null, order?: Order): string {
  const query = new URLSearchParams([...(album ? [['for', album]] : []), ...conditions, ...(order && mayOrder(conditions) ? [['order', order]] : [])]);
  return query.size ? `${path}?${query}` : path;
}

const key = (condition: Condition) => condition.join('=');
/** Names that the server has said once, so that a chosen suggestion does not have to be asked for again. */
const known = new Map<string, string>();
/** The person who may know them. */
let knownBy: string | undefined;

function knownNames() {
  const person = session.current?.user.id;
  if (person !== knownBy) known.clear();
  knownBy = person;
  return known;
}

export function remember({ condition, label }: Pick<Suggestion, 'condition' | 'label'>) {
  const found = conditionOf(condition);
  if (found) knownNames().set(key(found), label);
}

/** What a label says, if that is known without asking. */
export function nameOf([kind, value]: Condition): string | undefined {
  if (kind === 'is') return t.search.named[value as Named];
  if (kind === 'area') return t.search.area;
  if (kind === 'like') return t.search.similar;
  if (kind === 'meaning') return t.search.showing(value);
  if (kind === 'words') return t.search.quoted(value);
  if (kind === 'camera') return value;
  if (kind === 'country') return countryName(value);
  if (kind === 'library') return session.current?.memberships.find(({ library_id }) => library_id === value)?.library_name;
  if (kind === 'added' && /^\d{4}-\d\d-\d\d$/.test(value)) return t.search.addedOn(dayTitle(value, true));
  if (kind === 'taken' && /^\d{4}(-\d\d){0,2}$/.test(value)) {
    return value.length === 4 ? value : value.length === 7 ? monthName(value) : dayTitle(value, true);
  }
  const [, year, season] = (kind === 'taken' && /^(\d{4})-(spring|summer|autumn|winter)$/.exec(value)) || [];
  // Winter goes on into the next year.
  if (year) return t.search.season(season as 'winter', season === 'winter' ? `${year}/${String(Number(year) + 1).slice(-2)}` : year);
  const name = knownNames().get(key([kind, value]));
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

/** One of the conditions of a selection. `or` means that this one or the one before is enough. */
export type NamedCondition = { condition: Selection; label?: string; missing?: boolean; or?: boolean };

function saying({ condition, label, missing }: NamedCondition): string | undefined {
  if (missing) return t.search.gone;
  if (label) remember({ condition, label });
  const known = conditionOf(condition);
  const name = known ? nameOf(known) : undefined;
  if (name) return name;
  if (condition.favourite === 'mine') return t.pages.favourites;
  if (condition.person === null) return t.search.nameless;
  const { place, added } = condition as { place?: unknown; added?: { from?: string; before?: string } };
  if (place && typeof place === 'object') return t.search.area;
  // An album keeps the day from which it began to count. A program can also say when that ends.
  // At midnight, that is the end of the day before.
  const last = added?.before && (/[1-9]/.test(added.before.slice(10)) ? added.before : moved(added.before, -1)).slice(0, 10);
  if (added?.from) return last ? t.search.addedDuring(period(added.from, last)) : t.search.addedSince(dayTitle(added.from.slice(0, 10), true));
  if (last) return t.search.addedUntil(dayTitle(last, true));
  const text = JSON.stringify(condition);
  const fitting = names.find((one) => JSON.stringify(named[one]) === text);
  return fitting ? t.search.named[fitting] : label;
}

/** Conditions in one sentence: “Sopot or Hel, 2023”. */
export const sentence = (conditions: NamedCondition[]) => conditions.reduce((said, one) => {
  const name = saying(one);
  return !name ? said : !said ? name : `${said}${one.or ? ` ${t.search.or} ` : ', '}${name}`;
}, '');
