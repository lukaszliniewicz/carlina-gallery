import { describe, expect, it } from 'vitest';
import { moved } from './dates';
import { countryName, positionIn } from './places-by-hand';

describe('a place by hand', () => {
  it.each([
    ['54.608, 18.801', 54.608, 18.801], ['54.608 18.801', 54.608, 18.801], ['(-33.86,151.21)', -33.86, 151.21],
    ['54.608°, 18.801°', 54.608, 18.801], ['-1;-2', -1, -2]
  ])('takes %s for a position', (text, latitude, longitude) => {
    expect(positionIn(text)).toEqual({ latitude, longitude });
  });

  it.each(['Hel', '54', '91, 10', '10, 181', '00-950', '54.6, 18.8, 3'])('takes %s for a name', (text) => {
    expect(positionIn(text)).toBeUndefined();
  });

  it('writes countries out', () => expect(countryName('PL')).toBe('Poland'));
});

describe('a date by hand', () => {
  it.each([
    ['2024-07-19T23:30:00', 60, '2024-07-20T00:30:00'], ['2024-03-01T00:10:00', -20, '2024-02-29T23:50:00'],
    ['2024-03-31T01:30:00', 60, '2024-03-31T02:30:00'], ['2024-07-19', -1440, '2024-07-18T00:00:00']
  ])('moves %s by %i minutes', (taken, minutes, then) => {
    expect(moved(taken, minutes)).toBe(then);
  });
});
