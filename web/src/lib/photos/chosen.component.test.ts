import { beforeEach, describe, expect, it } from 'vitest';
import { fakeServer, type RecordedRequest } from '../../test/fake-server';
import { monthOfPhotos, summary } from '../../test/photos';
import { Chosen } from './chosen.svelte';
import { PhotoList } from './list.svelte';

const months = ['2024-09', '2024-08', '2024-07'];
const photos = Object.fromEntries(months.map((month) => [month, monthOfPhotos(month, 3)]));
const ids = (month: string) => photos[month].map(({ id }) => id);

let list: PhotoList;
let chosen: Chosen;

beforeEach(async () => {
  fakeServer({
    'GET /api/v1/photos/months': { months: months.map((month) => summary(month, photos[month])), undated: { photos: 0, width: 0 } },
    'GET /api/v1/photos': ({ query }: RecordedRequest) => ({ photos: photos[query.get('month')!], next: null })
  });
  list = new PhotoList({ selection: { album: 'a' } });
  await list.refresh();
  chosen = new Chosen(list);
});

describe('chosen photos', () => {
  it('reach from one photo to another in either direction, also over months that are not loaded', async () => {
    const [first, last] = [photos['2024-09'][1], photos['2024-07'][0]];
    await chosen.pick(last);
    await chosen.pick(first, true);
    expect(chosen.which()).toEqual({ photos: expect.arrayContaining([...ids('2024-09').slice(1), ...ids('2024-08'), last.id]) });
    expect(chosen.count).toBe(6);
  });

  it('can be all photos but some, without naming the others', async () => {
    chosen.all();
    expect(chosen.which()).toEqual({ selection: { album: 'a' }, expected: 9 });
    await chosen.pick(photos['2024-08'][0]);
    expect(chosen.count).toBe(8);
    expect(chosen.has(ids('2024-08')[0])).toBe(false);
    expect(chosen.has(ids('2024-07')[0])).toBe(true);
    expect(chosen.which()).toEqual({ selection: { all: [{ album: 'a' }, { not: { photos: [ids('2024-08')[0]] } }] }, expected: 8 });
  });

  it('are none again after the last one is taken out', () => {
    chosen.all();
    for (const month of months) chosen.mark(photos[month], false);
    expect(chosen.everything).toBe(false);
    expect(chosen.count).toBe(0);
    expect(chosen.which()).toEqual({ photos: [] });
  });
});
