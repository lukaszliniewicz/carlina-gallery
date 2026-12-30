import { afterEach, describe, expect, it, vi } from 'vitest';

async function open(browser: string[], chosen?: string) {
  vi.resetModules();
  vi.spyOn(navigator, 'languages', 'get').mockReturnValue(browser);
  localStorage.clear();
  if (chosen) localStorage.setItem('language', chosen);
  const texts = await import('./index');
  await texts.chooseTexts();
  return texts;
}

describe('the language', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    localStorage.clear();
  });

  it('is the first one of the browser that the gallery speaks, until somebody chooses', async () => {
    expect((await open(['de-DE', 'pl', 'en'])).t.pages.trash).toBe('Kosz');
    expect(document.documentElement.lang).toBe('pl');
    expect((await open(['de-DE'])).t.pages.trash).toBe('Trash');
    expect((await open(['pl-PL'], 'en')).t.pages.trash).toBe('Trash');
    expect((await open(['en-GB'], 'pl')).locale).toBe('pl-PL');
    expect((await open(['pl'], 'nonsense')).language).toBe('pl');
  });

  it('counts in Polish as people do', async () => {
    const { t } = await open(['pl']);
    expect([1, 2, 5, 12, 22, 112, 1204, 100_000].map((photos) => t.photos.count(photos).replaceAll('\u00a0', ' '))).toEqual([
      '1 zdjęcie', '2 zdjęcia', '5 zdjęć', '12 zdjęć', '22 zdjęcia', '112 zdjęć', '1204 zdjęcia', '100 000 zdjęć'
    ]);
    expect([5, 90, 4000].map(t.descriptions.left)).toEqual(['jeszcze około: 5 minut', 'jeszcze około: 2 godziny', 'jeszcze około: 3 dni']);
  });

  it('names months, seasons and countries', async () => {
    await open(['pl']);
    const { nameOf } = await import('../search/labels');
    expect([['taken', '2024-07'], ['taken', '2024-winter'], ['country', 'PL']].map((condition) => nameOf(condition as never))).toEqual(['Lipiec 2024', 'Zima 2024/25', 'Polska']);
  });
});
