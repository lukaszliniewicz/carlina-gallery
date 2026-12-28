import { addressOf, conditionsIn, selectionOf } from '../search/labels';
import type { Question } from './api';

/** The address of a photo says through which photos its arrows lead. */
export function questionIn(search: string): Question {
  const query = new URLSearchParams(search);
  if (query.has('trash')) return { selection: { trashed: true }, sort: 'trashed' };
  const album = query.get('album');
  if (album) return { selection: { album }, ...(query.has('by-hand') ? { sort: 'album' } : { oldestFirst: true }) };
  // Only what is directly in the folder. The label for a folder has what is below it as well.
  const inside = query.get('inside');
  if (inside) return { selection: { folder: inside } };
  const conditions = conditionsIn(search);
  const all = [...(query.has('favourites') ? [{ favourite: 'mine' }] : []), ...conditions.map(selectionOf)];
  if (!all.length) return {};
  const best = conditions.some(([kind]) => kind === 'meaning' || kind === 'like');
  return { selection: all.length > 1 ? { all } : all[0], ...(best && { sort: 'meaning' }) };
}

/** The page with these photos. */
export function pageOf(search: string) {
  const query = new URLSearchParams(search);
  const album = query.get('album');
  if (album) return `/albums/${album}`;
  const inside = query.get('inside');
  if (inside) return `/folders/${inside}`;
  return query.has('trash') ? '/trash' : addressOf(query.has('favourites') ? '/favourites' : '/photos', conditionsIn(search));
}

export const isTrash = ({ sort }: Question) => sort === 'trashed';
