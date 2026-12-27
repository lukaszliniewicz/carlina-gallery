import type { Question } from './api';

/** The address of a photo says through which photos its arrows lead. */
export function questionIn(search: string): Question {
  const query = new URLSearchParams(search);
  if (query.has('trash')) return { selection: { trashed: true }, sort: 'trashed' };
  return query.has('favourites') ? { selection: { favourite: 'mine' } } : {};
}

/** The page with these photos. */
export function pageOf(search: string) {
  const query = new URLSearchParams(search);
  return query.has('trash') ? '/trash' : query.has('favourites') ? '/favourites' : '/photos';
}

export const isTrash = ({ sort }: Question) => sort === 'trashed';
