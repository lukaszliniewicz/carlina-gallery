import { addressOf, conditionsIn, mannerIn, selectionsOf } from '../search/labels';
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
  const all = [...(query.has('favourites') ? [{ favourite: 'mine' }] : []), ...selectionsOf(conditions)];
  if (!all.length) return {};
  // Among photos that show two things, nobody can say which fit best.
  const best = conditions.filter(([kind]) => kind === 'meaning' || kind === 'like').length === 1;
  const { order } = mannerIn(search);
  return {
    selection: all.length > 1 ? { all } : all[0],
    ...(best && { sort: 'meaning' }), ...(order && { byDate: true }), ...(order === 'oldest' && { oldestFirst: true })
  };
}

/** The page with these photos. */
export function pageOf(search: string) {
  const query = new URLSearchParams(search);
  const album = query.get('album');
  if (album) return `/albums/${album}`;
  const inside = query.get('inside');
  if (inside) return `/folders/${inside}`;
  return query.has('trash') ? '/trash' : addressOf(query.has('favourites') ? '/favourites' : '/', conditionsIn(search), null, mannerIn(search));
}

export const isTrash = ({ sort }: Question) => sort === 'trashed';
