import type { Previews } from '../previews.svelte';
import type { Area, Face } from '../people/api';
import { ask } from '../request';

/** What every list says about a photo. */
export type Photo = {
  id: string;
  /** Another one after the file has changed. */
  version: string;
  library: string;
  name: string;
  kind: string;
  /** As shown, after turning. */
  width: number;
  height: number;
  /** What a clock showed where the photo was taken, without a time zone. */
  taken: string | null;
  /** Minutes of that clock ahead of UTC. */
  offset: number | null;
  day_only: boolean;
  added: string;
  place?: string;
  favourite: boolean;
  rating?: number;
  previews: Previews;
  /** When it was moved to the trash, only in lists of the trash. */
  trashed?: string;
};

/** How many photos there are in a month, and how much room they need. */
export type Month = {
  month: string;
  photos: number;
  days: number;
  /** The sum of width divided by height. */
  width: number;
};

/** Which photos are wanted. Nothing means all of them. The server explains the conditions. */
export type Selection = { [condition: string]: unknown };

/**
 * `album` is the order that somebody has given to the photos of an album, and `meaning` begins with those that fit best.
 * These two have no months, unless those that fit best are shown by date.
 */
export type Sort = 'taken' | 'added' | 'trashed' | 'album' | 'meaning';

export type Question = {
  selection?: Selection;
  sort?: Sort;
  /** The other way round, for photos that tell a story */
  oldestFirst?: boolean;
  /** Only for `meaning`: the photos that fit well, in the order of time. Between them, poor ones would be in the way. */
  byDate?: boolean;
};

/** Stands for the photos without a date. */
export const undated = 'none';
/** Stands for all photos of a list that has no months. */
export const whole = 'all';

export const withoutMonths = ({ sort, byDate }: Question) => sort === 'album' || (sort === 'meaning' && !byDate);

/** The same photos without those that do not fit some words well. */
export function fitting(selection: Selection = {}): Selection {
  if (Array.isArray(selection.all)) return { all: selection.all.map(fitting) };
  return 'meaning' in selection ? { meaning: selection.meaning, good: true } : selection;
}

function address(path: string, { selection, sort }: Question, more: Record<string, string> = {}) {
  const query = new URLSearchParams(more);
  if (selection) query.set('selection', JSON.stringify(selection));
  if (sort) query.set('sort', sort);
  return query.size ? `${path}?${query}` : path;
}

/** The months with photos, in the order of the list. Photos without a date come last. */
export async function months(question: Question, signal?: AbortSignal): Promise<Month[]> {
  const found = await ask<{ months: Month[]; undated: { photos: number; width: number } }>(
    address('/api/v1/photos/months', question.sort === 'album' ? { selection: question.selection } : question), { signal }
  );
  const dated = question.oldestFirst ? found.months.toReversed() : found.months;
  const all = found.undated.photos ? [...dated, { month: undated, days: 1, ...found.undated }] : dated;
  if (question.sort !== 'album' || !all.length) return all;
  const sum = (count: (month: Month) => number) => all.reduce((total, month) => total + count(month), 0);
  return [{ month: whole, days: 1, photos: sum(({ photos }) => photos), width: sum(({ width }) => width) }];
}

export async function photosOfMonth(question: Question, month: string, signal?: AbortSignal): Promise<Photo[]> {
  return (await allPages(question, month, signal)).photos;
}

/** Also says how many more photos the model for search by meaning does not know yet. */
export const bestPhotos = (question: Question, signal?: AbortSignal) => allPages(question, whole, signal);

async function allPages(question: Question, month: string, signal?: AbortSignal) {
  const photos: Photo[] = [];
  let unprepared = 0;
  let after = '';
  do {
    const page = await ask<{ photos: Photo[]; next: string | null; unprepared?: number }>(
      address('/api/v1/photos', question, { ...(month === whole ? {} : { month }), limit: '500', ...(after ? { after } : {}) }), { signal }
    );
    photos.push(...page.photos);
    unprepared += page.unprepared ?? 0;
    after = page.next ?? '';
  } while (after);
  return { photos: question.oldestFirst && question.sort !== 'meaning' ? photos.reverse() : photos, unprepared };
}

/** The model that has looked at a photo, and when. `corrected` means that a person has said what is shown. */
type SeenBy = { model?: string; at?: string; corrected?: boolean };

/** What the gallery knows about one photo. Parts that are not known are left out. */
export type Details = {
  photo: Photo;
  /** Where the date comes from. */
  taken_from?: string;
  location?: { latitude: number; longitude: number; from: string; /** The number of the place in the list of places */ place?: number };
  camera?: {
    make?: string;
    model?: string;
    lens?: string;
    /** In millimetres */
    focal_length?: number;
    focal_length_35mm?: number;
    aperture?: number;
    /** In seconds */
    exposure?: number;
    iso?: number;
  };
  file: { type: string; size: number; source?: string; folder?: { id: string; path: string } };
  caption?: string;
  /** What a model has seen. A part is missing if nobody has looked for it, and empty if there is nothing of the kind. */
  description?: { text: string } & SeenBy;
  text?: { text: string } & SeenBy;
  landmarks?: { names: string[] } & SeenBy;
  tags: { id: string; name: string; from: 'person' | 'ai' }[];
  albums: { id: string; name: string }[];
  /** From left to right. Only those who may give names see faces without one. Somebody has marked those that are `by_hand`. */
  /** Without an area, somebody is in the photo whose face cannot be seen. */
  faces?: { face: Face; area?: Area; by_hand?: boolean; person: { id: string; name: string; hidden?: boolean } }[];
  added_by?: string;
  may: { change: boolean; /** Date and place */ correct: boolean; trash: boolean; /** Another name or folder for the file */ files?: boolean; download: boolean; no_download?: 'place_withheld'; /** There are others that look like it. */ like?: boolean };
};

export const detailsOf = (id: string, signal?: AbortSignal) =>
  ask<Details>(`/api/v1/photos/${encodeURIComponent(id)}`, { signal });

/** The day under which a list has a photo, empty for one without a date. */
export const dayOf = (photo: Photo, question: Question) =>
  (withoutMonths(question) ? undefined : question.sort === 'added' ? photo.added : question.sort === 'trashed' ? photo.trashed : photo.taken)?.slice(0, 10) ?? '';

export const monthOf = (photo: Photo, question: Question) =>
  withoutMonths(question) ? whole : dayOf(photo, question).slice(0, 7) || undated;
