import { expect, it } from 'vitest';
import { monthOfPhotos } from '../../test/photos';
import type { Selection } from './api';
import { applied, type Change } from './changes';

const [photo] = monthOfPhotos('2024-07', 1);

it('shows at once what a change does to a list', () => {
  const change = (what: Change, selection: Selection = {}) => applied(photo, what, { selection });
  expect(change({ rename: { name: 'Beach' } })?.name).toBe('Beach.jpg');
  expect(change({ rating: null })?.rating).toBeUndefined();
  expect(change({ trash: true })).toBeUndefined();

  // A photo leaves the page of its folder, but not a page that has it anyway.
  const move = { move: { to: 'o', number: true } };
  expect(change(move, { folder: 'h' })).toBeUndefined();
  expect(change(move, { folder: 'o' })).toBe(photo);
  expect(change(move, { folder: 'a', subfolders: true })).toBe(photo);
  expect(change(move)).toBe(photo);
});
