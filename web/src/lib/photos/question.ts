import type { Question } from './api';

/** The address of a photo says through which photos its arrows lead. */
export function questionIn(search: string): Question {
  return new URLSearchParams(search).has('favourites') ? { selection: { favourite: 'mine' } } : {};
}

/** The page with these photos. */
export const pageOf = (search: string) => (new URLSearchParams(search).has('favourites') ? '/favourites' : '/photos');
