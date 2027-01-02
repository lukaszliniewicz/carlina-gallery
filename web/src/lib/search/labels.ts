import { boxOf, selectionIn } from '../map/api';
import type { Selection } from '../photos/api';
import type { Suggestion } from '../photos/changes';
import { dayTitle, monthName, moved, period } from '../photos/dates';
import { countryName } from '../photos/places-by-hand';
import { ask } from '../request';
import { session } from '../session.svelte';
import { t } from '../text';
import type { IconName } from '../ui/Icon.svelte';

/** One condition as it stands in the address of a page: `tag=…`, `taken=2024-07`, `is=raw`. A minus leaves these photos out: `-tag=…`. */
export type Condition = [kind: Kind | `-${Kind}`, value: string];

/** What nobody would find by typing what they look for. Their names are in the texts. */
const named = {
  favourite: { favourite: 'mine' },
  raw: { type: 'raw' },
  'one-star': { rating: { min: 1 } },
  'two-stars': { rating: { min: 2 } },
  'three-stars': { rating: { min: 3 } },
  'four-stars': { rating: { min: 4 } },
  'five-stars': { rating: { min: 5 } },
  located: { located: true },
  'no-place': { not: { located: true } },
  get recent() {
    return { added: { from: new Date(Date.now() - 30 * 86_400_000).toISOString().slice(0, 10) } };
  }
} satisfies Record<string, Selection>;

export type Named = keyof typeof named;
export const names = Object.keys(named) as Named[];
/** What a photo can have, whatever it is. A place has names for both sides above. */
export const things = ['people', 'text', 'caption', 'date', 'camera', 'tag', 'album'] as const;
export type Thing = (typeof things)[number];

export const starred = ['one-star', 'two-stars', 'three-stars', 'four-stars', 'five-stars'] as const satisfies Named[];

/** Kinds of file, by the ending that the server knows them by. */
export const types = { jpg: 'JPEG', heic: 'HEIC', png: 'PNG', webp: 'WebP', avif: 'AVIF', jxl: 'JPEG XL', tif: 'TIFF' } as const;
export type FileType = keyof typeof types;

/** More photos than this fit so badly that nobody wants to see them. */
const best = 500;

const selections = {
  place: (value) => ({ place: Number(value) }),
  country: (value) => ({ country: value }),
  area: (value) => selectionIn(boxOf(value)!),
  /** With all tags below it, so that nobody who leaves out documents gets receipts */
  tag: (value) => ({ tag: value, below: true }),
  /** Somebody whose face is in the photo */
  person: (value) => ({ person: value }),
  /** A year, a month, a day, a season, or the first and the last day with two dots between them */
  taken: (value) => {
    const [from, last] = value.split('..');
    return { taken: last === undefined ? value : { ...(from && { from }), ...(last && { before: moved(last, 24 * 60).slice(0, 10) }) } };
  },
  /** The day on which the gallery got it, in UTC */
  added: (value) => ({ added: value }),
  camera: (value) => ({ camera: value }),
  uploader: (value) => ({ uploader: value }),
  folder: (value) => ({ folder: value, subfolders: true }),
  /** `album` alone in an address is the page of that album. */
  'in-album': (value) => ({ album: value }),
  type: (value) => ({ type: value }),
  library: (value) => ({ library: value }),
  words: (value) => ({ words: value }),
  /** A part of the name of the file. Words with a space between them belong together. */
  name: (value) => ({ name: value.includes(' ') ? `"${value}"` : value }),
  has: (value) => ({ has: value }),
  /** What a photo shows, in the words of a person */
  meaning: (value) => ({ meaning: value, best }),
  /** What looks like another photo */
  like: (value) => ({ like: value, best }),
  is: (value) => named[value as Named]
} satisfies Record<string, (value: string) => Selection>;

export type Kind = keyof typeof selections;

const isKind = (name: string): name is Kind => Object.hasOwn(selections, name);

export const leavesOut = ([kind]: Condition) => kind.startsWith('-');

/** The condition without its minus */
const plain = ([kind, value]: Condition): [kind: Kind, value: string] => [kind.replace(/^-/, '') as Kind, value];

/** Of what a photo shows, a model only knows what comes closest. Nothing is far enough from it to be left out. */
const mayTurn = (kind: Kind) => kind !== 'meaning' && kind !== 'like';

/** What have names for both sides */
const opposites: Partial<Record<string, Named>> = { located: 'no-place', 'no-place': 'located' };

/** The photos that this condition leaves out, if it can be turned round. */
export function turned(condition: Condition): Condition | undefined {
  const [kind, value] = plain(condition);
  if (leavesOut(condition)) return [kind, value];
  const opposite = kind === 'is' && opposites[value];
  return opposite ? ['is', opposite] : mayTurn(kind) ? [`-${kind}`, value] : undefined;
}

export const iconOf = (condition: Condition) => icons[plain(condition)[0]];

const icons: Record<Kind, IconName> = {
  place: 'place', country: 'place', area: 'place', tag: 'tag', person: 'people', taken: 'date', added: 'date', camera: 'camera', uploader: 'person', folder: 'folder', 'in-album': 'album', type: 'file', library: 'photos', words: 'search', name: 'file', has: 'photos', meaning: 'photos', like: 'photos', is: 'photos'
};

/** A year, a month or a day that is in the calendar. The server knows what else can be a time. */
export function inCalendar(value: string): boolean {
  if (value.includes('..')) {
    const days = value.split('..');
    return days.length === 2 && days.some(Boolean) && days.every((day) => !day || (day.length === 10 && inCalendar(day))) && (!days[0] || !days[1] || days[0] <= days[1]);
  }
  if (!/^\d{4}(-\d\d){0,2}$/.test(value)) return true;
  const day = `${value}-01-01`.slice(0, 10);
  const time = Date.parse(`${day}T00:00:00Z`);
  return !Number.isNaN(time) && new Date(time).toISOString().startsWith(day);
}

const valid = (kind: Kind, value: string) =>
  kind === 'taken' ? inCalendar(value) : kind === 'added' ? !value.includes('..') && inCalendar(value) : kind === 'type' ? Object.hasOwn(types, value) : kind === 'is' ? Object.hasOwn(named, value) : kind === 'has' ? things.includes(value as Thing) : kind === 'area' ? !!boxOf(value) : kind === 'place' ? /^\d+$/.test(value) : kind === 'country' ? /^[A-Z]{2}$/.test(value) : true;

/** The conditions in an address, in its order, and each of them once. */
export const conditionsIn = (search: string): Condition[] =>
  [...new URLSearchParams(search)].filter((pair, index, all): pair is Condition => {
    const [kind, value] = plain(pair as Condition);
    return isKind(kind) && (pair[0] === kind || mayTurn(kind)) && valid(kind, value) && index === all.findIndex((other) => String(other) === String(pair));
  });

/** Of these, a photo can have several. Two labels mean both of them, and one label can name some of which one is enough: `tag=….or.…`. */
const several = new Set<Kind>(['tag', 'person', 'in-album']);
const between = '.or.';

/** What one label names, without its minus */
function partsOf(condition: Condition): [kind: Kind, value: string][] {
  const [kind, value] = plain(condition);
  return several.has(kind) ? [...new Set(value.split(between))].map((one) => [kind, one]) : [[kind, value]];
}

/** Whether this label names several things of which one is enough */
export const isEither = (condition: Condition) => partsOf(condition).length > 1;

/** One label for both, if there can be one */
export const eitherOf = (one: Condition, other: Condition): Condition | undefined =>
  one[0] === other[0] && several.has(one[0] as Kind) ? [one[0], partsOf([one[0], `${one[1]}${between}${other[1]}`]).map(([, value]) => value).join(between)] : undefined;

/** What a photo has to fulfil for this label. Without “one or the other” is without both. */
function selectionsFor(condition: Condition): Selection[] {
  const parts = partsOf(condition).map(([kind, value]): Selection => selections[kind](value));
  return leavesOut(condition) ? parts.map((not) => ({ not })) : parts.length > 1 ? [{ any: parts }] : parts;
}

/** A photo has only one of each of these, so two labels of the same kind mean one or the other. */
const single: Partial<Record<Kind, string>> = {
  place: 'place', country: 'place', taken: 'taken', added: 'added', camera: 'camera', uploader: 'uploader', folder: 'folder', type: 'type', library: 'library'
};

/** What a condition is an alternative to. The first and the last day are limits, and never that. */
function choiceOf([kind, value]: Condition): string | undefined {
  if (kind === 'is') return value === 'raw' ? single.type : undefined;
  return kind === 'taken' && value.includes('..') ? undefined : (single as Partial<Record<string, string>>)[kind];
}

/** Whether two labels beside each other mean one or the other */
export const alternatives = (one: Condition, other: Condition) => !!choiceOf(one) && choiceOf(one) === choiceOf(other);

/** Within a group, one of the conditions is enough. */
export const groupsOf = (conditions: Condition[]): Condition[][] =>
  Object.values(Object.groupBy(conditions, (condition, index) => choiceOf(condition) ?? `${condition[0]} ${index}`)).map((group) => group!);

export const selectionsOf = (conditions: Condition[]): Selection[] =>
  groupsOf(conditions).flatMap((group) => (group.length > 1 ? [{ any: group.flatMap(selectionsFor) }] : selectionsFor(group[0])));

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

/** How somebody wants to see the photos that fit some words best. */
export type Manner = {
  order?: Order;
  /** How many of the best ones a model looks at again, as soon as the page opens */
  look?: number;
  /** The key of that model. Without one, it is the first that there is. */
  with?: string;
};

export function mannerIn(search: string): Manner {
  if (!mayOrder(conditionsIn(search))) return {};
  const query = new URLSearchParams(search);
  const [order, look, model] = ['order', 'look', 'with'].map((name) => query.get(name));
  return {
    ...((order === 'newest' || order === 'oldest') && { order }),
    ...(look && /^[1-9]\d{0,2}$/.test(look) && Number(look) <= best && { look: Number(look), ...(model && { with: model }) })
  };
}

/** `album` is the one for which photos are being chosen. */
export function addressOf(path: string, conditions: Condition[], album?: string | null, manner: Manner = {}): string {
  const query = new URLSearchParams([
    ...(album ? [['for', album]] : []), ...conditions,
    ...(mayOrder(conditions) ? Object.entries(manner).filter(([, value]) => value).map(([name, value]) => [name, String(value)]) : [])
  ]);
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

/** The same where an album is a condition among others. */
export const filterOf = (selection: Selection): Condition | undefined =>
  (typeof selection.album === 'string' ? ['in-album', selection.album] : conditionOf(selection));

export function remember({ condition, label }: Pick<Suggestion, 'condition' | 'label'>) {
  const found = filterOf(condition);
  if (found) knownNames().set(key(found), label);
}

/** What a label says, if that is known without asking. `unknown` stands for one of several whose name is missing. */
export function nameOf(condition: Condition, unknown?: string): string | undefined {
  const names = partsOf(condition).map((part, _, all) => nameOfPlain(...part) ?? (all.length > 1 ? unknown : undefined));
  const name = names.includes(undefined) ? undefined : names.join(` ${t.search.or} `);
  if (!leavesOut(condition)) return name;
  return absenceOf(condition) ?? (name && t.search.leftOut(name));
}

/** Some of what is left out has words of its own. “No face found” does not promise that there is none. */
export function absenceOf(condition: Condition): string | undefined {
  const [kind, value] = plain(condition);
  return leavesOut(condition) && (kind === 'has' || kind === 'is') ? (t.search.absent as Partial<Record<string, string>>)[value] : undefined;
}

function nameOfPlain(kind: Kind, value: string): string | undefined {
  if (kind === 'is') return t.search.named[value as Named];
  if (kind === 'has') return t.search.present[value as Thing];
  if (kind === 'name') return t.search.inFileName(value.replaceAll('"', ''));
  if (kind === 'area') return t.search.area;
  if (kind === 'like') return t.search.similar;
  if (kind === 'meaning') return t.search.showing(value);
  if (kind === 'words') return t.search.quoted(value);
  if (kind === 'camera') return value;
  if (kind === 'type') return t.search.files(types[value as FileType]);
  if (kind === 'country') return countryName(value);
  if (kind === 'library') return session.current?.memberships.find(({ library_id }) => library_id === value)?.library_name;
  if (kind === 'added' && /^\d{4}-\d\d-\d\d$/.test(value)) return t.search.addedOn(dayTitle(value, true));
  if (kind === 'taken' && /^\d{4}(-\d\d){0,2}$/.test(value)) {
    return value.length === 4 ? value : value.length === 7 ? monthName(value) : dayTitle(value, true);
  }
  if (kind === 'taken' && value.includes('..')) return during(selections.taken(value).taken as Period, [(days) => days, t.search.takenSince, t.search.takenUntil]);
  const [, year, season] = (kind === 'taken' && /^(\d{4})-(spring|summer|autumn|winter)$/.exec(value)) || [];
  // Winter goes on into the next year.
  if (year) return t.search.season(season as 'winter', season === 'winter' ? `${year}/${String(Number(year) + 1).slice(-2)}` : year);
  const name = knownNames().get(key([kind, value]));
  return name && kind === 'uploader' ? t.search.addedBy(name) : name;
}

/** Asks for the names that are missing. A thing that is gone or hidden stays without one. */
export async function learnNames(conditions: Condition[], signal?: AbortSignal) {
  const missing = conditions.flatMap(partsOf).filter((condition) => !nameOf(condition));
  if (!missing.length) return;
  const query = new URLSearchParams({ selection: JSON.stringify({ all: missing.flatMap(selectionsFor) }) });
  const { labels } = await ask<{ labels: { label?: string; condition: Selection }[] }>(`/api/v1/photos/labels?${query}`, { signal });
  for (const { label, condition } of labels) if (label) remember({ label, condition });
}

/** One of the conditions of a selection. `or` means that this one or the one before is enough. */
export type NamedCondition = { condition: Selection; label?: string; missing?: boolean; or?: boolean };

type Period = { from?: string; before?: string };

/** The words for both sides, for the beginning alone and for the end alone. */
function during({ from, before }: Period = {}, [both, since, until]: ((days: string) => string)[]): string | undefined {
  // At midnight, that is the end of the day before.
  const last = before && (/[1-9]/.test(before.slice(10)) ? before : moved(before, -1)).slice(0, 10);
  if (from) return last ? both(period(from, last)) : since(dayTitle(from.slice(0, 10), true));
  return last && until(dayTitle(last, true));
}

function namedLike(condition: Selection): Named | undefined {
  const text = JSON.stringify(condition);
  return names.find((one) => JSON.stringify(named[one]) === text);
}

function saying({ condition, label, missing }: NamedCondition): string | undefined {
  if (missing) return t.search.gone;
  const fitting = namedLike(condition);
  if (condition.not) {
    if (fitting) return t.search.named[fitting];
    const inside = condition.not as Selection;
    const inner = namedLike(inside);
    const known: Condition | undefined = inner ? ['is', inner] : conditionOf(inside);
    const without = saying({ condition: inside, label });
    return (known && absenceOf([`-${plain(known)[0]}`, known[1]])) ?? (without && t.search.not(without));
  }
  if (label) remember({ condition, label });
  const known = conditionOf(condition);
  const name = known ? nameOf(known) : undefined;
  if (name) return name;
  if (condition.person === null) return t.search.nameless;
  const { place, added, taken } = condition as { place?: unknown; added?: Period; taken?: Period };
  if (place && typeof place === 'object') return t.search.area;
  // An album keeps the day from which it began to count.
  const when = during(added, [t.search.addedDuring, t.search.addedSince, t.search.addedUntil])
    ?? during(taken, [(days) => days, t.search.takenSince, t.search.takenUntil]);
  return when ?? (fitting ? t.search.named[fitting] : label);
}

/** Conditions in one sentence: “Sopot or Hel, 2023”. */
export const sentence = (conditions: NamedCondition[]) => conditions.reduce((said, one) => {
  const name = saying(one);
  return !name ? said : !said ? name : `${said}${one.or ? ` ${t.search.or} ` : ', '}${name}`;
}, '');
