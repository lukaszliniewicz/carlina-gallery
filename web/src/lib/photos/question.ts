import type { Question } from './api';

/** The address of a photo says through which photos its arrows lead. */
export function questionIn(search: string): Question {
  const query = new URLSearchParams(search);
  if (query.has('trash')) return { selection: { trashed: true }, sort: 'trashed' };
  const album = query.get('album');
  if (album) return { selection: { album }, ...(query.has('by-hand') ? { sort: 'album' } : { oldestFirst: true }) };
  return query.has('favourites') ? { selection: { favourite: 'mine' } } : {};
}

/** The page with these photos. */
export function pageOf(search: string) {
  const query = new URLSearchParams(search);
  const album = query.get('album');
  if (album) return `/albums/${album}`;
  return query.has('trash') ? '/trash' : query.has('favourites') ? '/favourites' : '/photos';
}

export const isTrash = ({ sort }: Question) => sort === 'trashed';
