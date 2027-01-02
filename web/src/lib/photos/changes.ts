import { APIError } from '../auth';
import { ask, follow } from '../request';
import type { Photo, Question, Selection } from './api';

/** Photos one by one, or all that belong to a selection, with the number that the person has seen. */
export type Which = { photos: string[] } | { selection: Selection; expected: number };

/** Exactly one thing that becomes different. */
export type Change =
  | { favourite: boolean }
  | { rating: number | null }
  /** IDs or names. A new name becomes a new tag. */
  | { add_tags: string[] }
  | { remove_tags: string[] }
  | { add_to_album: string }
  | { remove_from_album: string }
  /** Without a time if only the day is known. Nothing means the date from the file. */
  | { taken: { at: string } | { shift_minutes: number } | null }
  /** Nothing means the place from the file, which is not the same as no place. */
  | { location: { latitude: number; longitude: number } | { place: number } | { none: true } | null }
  | { caption: string }
  /** Both take the place of what a model has seen. */
  | { text: string }
  | { landmarks: string[] }
  /** Into a folder. A file whose name is taken there stays where it is, or gets a number. */
  | { move: { to: string; number: boolean } }
  /** For one photo. The name has no ending, because that stays. */
  | { rename: { name: string } }
  | { trash: true }
  | { restore: true };

export type Refusal = 'gone' | 'not_allowed' | 'not_yours' | 'other_nextcloud' | 'other_library' | 'new_tag' | 'read_only' | 'not_in_trash' | 'busy' | 'changed_since'
  | 'taken' | 'other_drive' | 'left_out' | 'changed' | 'away' | 'disk_full' | 'not_permitted' | 'drive_unsuitable'
  // by Nextcloud
  | 'refused' | 'locked' | 'no_room' | 'unreachable' | 'no_answer' | 'password_refused';

export type Outcome = {
  changed: number;
  unchanged: number;
  refused: { id: string; reason: Refusal }[];
  refused_total: number;
  /** Files in Nextcloud are still being moved. */
  pending: boolean;
  /** What leads back to how it was. Left out if that would be too much. */
  undo?: Step[];
  /** The entry in the log for a change of files, which leads back as well. */
  id?: string;
  /** Files that went along because they belong to a photo, such as its edits. */
  along?: number;
};

/** One change as the server takes it. */
export type Step = Which & { change: Change };

/** With its dot, or nothing. */
export const endingOf = (name: string) => /\.[^.]+$/.exec(name)?.[0] ?? '';

/** The most photos that can be named one by one. */
export const most = 10_000;

export const send = (step: Step, onprogress: (done: number, all: number) => void = () => {}) => follow<Outcome>('/api/v1/photos/changes', step, onprogress);

/** Undoes an entry of the log. */
export const takeBack = (id: string) => ask<Outcome>(`/api/v1/changes/${encodeURIComponent(id)}/undo`, { method: 'POST', body: {} });

/** Somebody has added or removed photos since the person saw their number. */
export const isOtherNumber = (error: unknown) => error instanceof APIError && error.code === 'other_number';

export type Common = { id: string; name: string; photos: number };

/** What some photos have in common, and how many there are. */
export type Summary = { photos: number; bytes: number; tags: Common[]; albums: Common[] };

/** For a selection without a number, the server says how many photos it has. With another number than expected, it says only that. */
export const summaryOf = (which: Which | { selection: Selection }, signal?: AbortSignal) =>
  ask<Summary>('/api/v1/photos/summary', { method: 'POST', body: which, signal });

/** Those of the photos that are in a selection. */
export const within = async (photos: string[], selection: Selection) =>
  (await ask<{ photos: string[] }>('/api/v1/photos/within', { method: 'POST', body: { photos, selection } })).photos;

/** The address of a ZIP file with the originals. It works once. */
export const archive = (which: Which) =>
  ask<{ address?: string; photos: number; unavailable?: number; place_withheld?: number }>('/api/v1/photos/archive', { method: 'POST', body: which });

export type Suggestion = {
  /** `meaning` is the text itself, for photos that show it. It comes where the gallery can search for that. */
  kind: 'place' | 'tag' | 'date' | 'camera' | 'person' | 'uploader' | 'folder' | 'album' | 'meaning';
  label: string;
  condition: Selection;
  photos?: number;
  /** One of its names is just the text that was asked for. */
  exact?: boolean;
};

/** `any-tag` finds tags also before their first photo, for somebody who wants to give one. */
export async function suggestions(text: string, more: { kind?: Suggestion['kind'] | 'any-tag'; selection?: Selection } = {}, signal?: AbortSignal) {
  const query = new URLSearchParams({ text });
  if (more.kind) query.set('kind', more.kind);
  if (more.selection) query.set('selection', JSON.stringify(more.selection));
  return (await ask<{ suggestions: Suggestion[] }>(`/api/v1/photos/suggestions?${query}`, { signal })).suggestions;
}

export type KnownPlace = { id: number; name: string; region?: string; country: string };

export const placesCalled = async (text: string, signal?: AbortSignal) =>
  (await ask<{ places: KnownPlace[] }>(`/api/v1/places?${new URLSearchParams({ text })}`, { signal })).places;

/** The page of a folder has only the photos that are directly in it. A list with subfolders has those in all folders below it. */
function leavesFolder(change: Change, { selection }: Question, above?: string[]) {
  if (!('move' in change) || typeof selection?.folder !== 'string' || selection.folder === change.move.to) return false;
  return !selection.subfolders || (above !== undefined && !above.includes(selection.folder));
}

/**
 * Whether the photos are somewhere else afterwards, so that a page with one of them goes on to the next. `above` has the
 * folders above the one into which they move, if they are known.
 */
export const leaves = (change: Change, question: Question, above?: string[]) =>
  'trash' in change || 'restore' in change || leavesFolder(change, question, above);

/** What a list of these photos can show at once, without asking the server again. */
export function applied(photo: Photo, change: Change, question: Question, above?: string[]): Photo | undefined {
  if (leaves(change, question, above)) return undefined;
  if ('remove_from_album' in change && question.selection?.album === change.remove_from_album) return undefined;
  if ('rename' in change) return { ...photo, name: change.rename.name + endingOf(photo.name) };
  if ('favourite' in change) return { ...photo, favourite: change.favourite };
  if ('rating' in change) return { ...photo, rating: change.rating ?? undefined };
  return photo;
}

/** Why a file could not be moved. The second line is about folders on the server, the third about photos that come out of a folder in the trash of Nextcloud. */
type MoveProblem =
  | 'refused' | 'busy' | 'no_trash' | 'not_allowed' | 'unknown' | 'failed'
  | 'changed' | 'away' | 'read_only' | 'not_permitted' | 'disk_full' | 'drive_unsuitable'
  | 'locked' | 'no_room' | 'unreachable' | 'password_refused';

/** What this person has moved to the trash or back, as far as it is not simply done. */
export type Moves = {
  pending: number;
  problems: { photo: Photo; tried: 'trash' | 'restore'; reason: MoveProblem; at: string }[];
};

export const moves = (signal?: AbortSignal) => ask<Moves>('/api/v1/photos/trash/problems', { signal });
