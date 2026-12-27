import { describe, expect, it } from 'vitest';
import type { Photo } from './api';
import { frameFor, guess, layOut, proportion } from './wall';

const shapes = [[4000, 3000], [3000, 4000], [6000, 4000], [9000, 2000], [1000, 3000], [0, 0]];
const photo = (number: number, taken: string) =>
  ({ id: String(number), width: shapes[number % shapes.length][0], height: shapes[number % shapes.length][1], taken }) as Photo;
const dateOf = ({ taken }: Photo) => taken ?? '';

/** Days with the given numbers of photos. */
const month = (...counts: number[]) =>
  counts.flatMap((count, day) => Array.from({ length: count }, (_, index) => photo(day * 7 + index, `2024-07-${31 - day}`)));

describe('wall of photos', () => {
  for (const width of [320, 390, 820, 1100, 2400]) {
    it(`shows every photo once, in order and within ${width} pixels`, () => {
      const frame = frameFor(width);
      for (const photos of [month(1), month(2, 1, 1, 3, 1), month(40, 1, 2, 200, 3), month(1, 1, 1, 1, 1, 1, 1, 1, 1, 1), month(3000)]) {
        const wall = layOut(photos, frame, dateOf);
        expect(wall.days.flatMap(({ tiles }) => tiles.map((tile) => tile.photo))).toEqual(photos);
        for (const day of wall.days) {
          expect(day.left + day.width).toBeLessThanOrEqual(width + 0.5);
          expect(day.top + day.height).toBeLessThanOrEqual(wall.height);
          for (const [index, tile] of day.tiles.entries()) {
            expect(tile.left + tile.width).toBeLessThanOrEqual(day.width + 0.5);
            expect(tile.top + tile.height).toBeLessThanOrEqual(day.height + 0.5);
            expect(tile.width / tile.height).toBeCloseTo(proportion(tile.photo));
            const next = day.tiles[index + 1];
            if (next) expect(next.top > tile.top || next.left > tile.left + tile.width).toBe(true);
          }
        }
      }
    });
  }

  it('lets short days share a row, and gives a long one rows that fill the width', () => {
    for (const width of [390, 1100]) {
      const frame = frameFor(width);
      const { days } = layOut(month(1, 1, 60), frame, dateOf);
      expect(days.map(({ top }) => top === 0)).toEqual([true, true, false]);
      const rows = [...Map.groupBy(days[2].tiles, ({ top }) => top).values()];
      expect(rows.length).toBeGreaterThan(8);
      for (const tiles of rows.slice(0, -1)) {
        expect(tiles.at(-1)!.left + tiles.at(-1)!.width).toBeCloseTo(width);
        expect(tiles[0].height).toBeGreaterThan(frame.row * 0.7);
        expect(tiles[0].height).toBeLessThan(frame.row * 1.45);
      }
    }
  });

  it('guesses the height of a month before it is loaded', () => {
    for (const width of [390, 1100]) {
      for (const photos of [month(5, 3, 8, 2), month(40, 1, 2, 200, 3), month(900)]) {
        const known = { photos: photos.length, days: new Set(photos.map(dateOf)).size, width: photos.reduce((all, one) => all + proportion(one), 0) };
        const real = layOut(photos, frameFor(width), dateOf).height;
        expect(Math.abs(guess(known, frameFor(width)) - real) / real).toBeLessThan(0.3);
      }
    }
  });
});
