import { en, type Text } from './en';

/** The languages of the interface, each by its own name. */
export const languages = { en: 'English', pl: 'Polski' };
export type Language = keyof typeof languages;

const key = 'language';
const isLanguage = (name: string | null): name is Language => name !== null && Object.hasOwn(languages, name);

/** The texts in the language of the interface. */
export let t: Text = en;

/** How dates and numbers are written. */
export let locale = 'en-GB';

export let language: Language = 'en';

/** What somebody has chosen, or else the first language of the browser that the gallery speaks. */
function wanted(): Language {
  try {
    const chosen = localStorage.getItem(key);
    if (isLanguage(chosen)) return chosen;
  } catch {
    // Without storage the browser decides.
  }
  return navigator.languages.map((name) => name.slice(0, 2)).find(isLanguage) ?? 'en';
}

/** Runs once, before anything is shown. */
export async function chooseTexts() {
  language = wanted();
  if (language === 'pl') {
    try {
      ({ pl: t } = await import('./pl'));
      locale = 'pl-PL';
    } catch {
      language = 'en';
    }
  }
  document.documentElement.lang = language;
}

/** Says whether the browser can remember it. If so, the page begins anew. */
export function setLanguage(chosen: Language): boolean {
  try {
    localStorage.setItem(key, chosen);
  } catch {
    return false;
  }
  location.reload();
  return true;
}
