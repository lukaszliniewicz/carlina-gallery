import { expect, it } from 'vitest';
import { dayName } from './dates';

it('names a day as the room allows, and never hides the year of an earlier one', () => {
  const today = new Date('2026-12-27T12:00:00');
  const names = (day: string) => [300, 200, 100, 60].map((room) => dayName(day, room, today));
  expect(names('2026-07-19')).toEqual(['Sunday 19 July', 'Sun 19 Jul', '19 Jul', '19 Jul']);
  expect(names('2023-02-24')).toEqual(['Friday, 24 February 2023', '24 Feb 2023', '24 Feb 2023', '24 Feb 23']);
});
