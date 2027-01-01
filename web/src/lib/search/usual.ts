import { mannerIn, type Manner } from './labels';

/** How somebody always wants to search on this device. */
export type Usual = Manner & { in: 'words' | 'meaning' };

const remembered = 'usual-search';

export function usual(): Usual | undefined {
  try {
    const last = localStorage.getItem(remembered) ?? '';
    const where = new URLSearchParams(last).get('in');
    if (where === 'words' || where === 'meaning') return { in: where, ...mannerIn(`?meaning=-&${last}`) };
  } catch {
    // Without storage nobody remembers.
  }
  return undefined;
}

/** Nothing to keep means that the search is as it was at first. */
export function keepUsual(wanted?: Usual) {
  try {
    if (!wanted) return localStorage.removeItem(remembered);
    const given = Object.entries(wanted).filter(([, value]) => value).map(([name, value]) => [name, String(value)]);
    localStorage.setItem(remembered, String(new URLSearchParams(given)));
  } catch {
    // The next time, it is the first way again.
  }
}
