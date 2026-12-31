export type Appearance = 'system' | 'light' | 'dark';

const key = 'appearance';

/** What `static/appearance.js` has applied already while the page was loading. */
export function getAppearance(): Appearance {
  const chosen = document.documentElement.dataset.theme;
  return chosen === 'light' || chosen === 'dark' ? chosen : 'system';
}

/** Whether the sidebar only shows small signs. `static/appearance.js` has applied that as well. */
export const isNarrow = () => document.documentElement.dataset.side === 'narrow';

export function setNarrow(narrow: boolean) {
  if (narrow) document.documentElement.dataset.side = 'narrow';
  else delete document.documentElement.dataset.side;
  try {
    if (narrow) localStorage.setItem('side', 'narrow');
    else localStorage.removeItem('side');
  } catch {
    // Without storage the choice lasts until the page is loaded again.
  }
}

export function setAppearance(appearance: Appearance) {
  if (appearance === 'system') delete document.documentElement.dataset.theme;
  else document.documentElement.dataset.theme = appearance;
  // The browser has a colour for its bar as well, one for each appearance.
  document.querySelectorAll<HTMLMetaElement>('meta[name="theme-color"]').forEach((bar, index) => {
    const own = index ? 'dark' : 'light';
    bar.media = appearance === 'system' ? `(prefers-color-scheme: ${own})` : appearance === own ? 'all' : 'not all';
  });
  try {
    if (appearance === 'system') localStorage.removeItem(key);
    else localStorage.setItem(key, appearance);
  } catch {
    // Without storage the choice lasts until the page is loaded again.
  }
}
