export const number = (count: number) => count.toLocaleString('pl-PL');

/** Polish has a form for 1, one for 2 to 4, 22 to 24 and so on, and one for all others. */
export const many = (one: string, few: string, others: string) => (count: number) =>
  `${number(count)} ${count === 1 ? one : count % 10 >= 2 && count % 10 <= 4 && (count % 100 < 12 || count % 100 > 14) ? few : others}`;

/** 1 zdjęcie, 2 zdjęcia, 5 zdjęć */
export const photos = many('zdjęcie', 'zdjęcia', 'zdjęć');

/** 1 twarz, 2 twarze, 5 twarzy */
export const faces = many('twarz', 'twarze', 'twarzy');

/** 1 plik, 2 pliki, 5 plików */
export const files = many('plik', 'pliki', 'plików');
