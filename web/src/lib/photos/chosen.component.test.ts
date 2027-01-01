import { beforeEach, describe, expect, it } from 'vitest';
import { fakeServer, status, type RecordedRequest } from '../../test/fake-server';
import { monthOfPhotos, summary } from '../../test/photos';
import { Chosen } from './chosen.svelte';
import { PhotoList } from './list.svelte';

const months = ['2024-09', '2024-08', '2024-07'];
const photos = Object.fromEntries(months.map((month) => [month, monthOfPhotos(month, 3)]));
const ids = (month: string) => photos[month].map(({ id }) => id);

let list: PhotoList;
let chosen: Chosen;
let server: ReturnType<typeof fakeServer>;

beforeEach(async () => {
  server = fakeServer({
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

  it('do not come back when a stretch of them is loaded too late', async () => {
    await chosen.pick(photos['2024-07'][0]);
    const late = chosen.pick(photos['2024-09'][0], true);
    chosen.clear();
    await late;
    expect(chosen.count).toBe(0);
  });

  it('are let go when something is done with them, without those that somebody has chosen since', async () => {
    const [one, two, three] = photos['2024-09'];
    chosen.mark([one, two], true);
    let release = chosen.release();
    chosen.mark([three], true);
    chosen.mark([two], true);
    release();
    expect(chosen.which()).toEqual({ photos: expect.arrayContaining([two.id, three.id]) });
    expect(chosen.count).toBe(2);

    chosen.release()();
    expect(chosen.count).toBe(0);
    chosen.all();
    chosen.release()();
    expect(chosen.count).toBe(0);
    chosen.mark([one], true);
    release = chosen.release();
    chosen.all();
    release();
    expect(chosen.everything).toBe(true);

    // All but two of them, and one of these two is chosen since.
    chosen.mark([one, two], false);
    release = chosen.release();
    chosen.mark([two], true);
    release();
    expect(chosen.which()).toEqual({ photos: [two.id] });
  });

  it('are asked for once when the page loads them already, and only the last one is chosen if that fails', async () => {
    list.want(list.blocks.filter(({ months }) => months.some(({ month }) => month === '2024-08')));
    await chosen.pick(photos['2024-07'][0]);
    await chosen.pick(photos['2024-09'][0], true);
    expect(server.calls('GET /api/v1/photos')).toHaveLength(3);

    server.on('GET /api/v1/photos', status(500));
    const other = new PhotoList({});
    await other.refresh();
    expect(await other.stretch(photos['2024-09'][0], photos['2024-07'][0])).toEqual([]);
    other.close();
  });

  it('are named one by one among the best ones for a search, so that no others take the place of the exceptions', async () => {
    const best = photos['2024-08'];
    server.on('GET /api/v1/photos', { photos: best, next: null });
    list = new PhotoList({ selection: { meaning: 'boats', best: 500 }, sort: 'meaning' });
    await list.refresh();
    chosen = new Chosen(list);
    chosen.all();
    await chosen.pick(best[0]);
    expect(chosen.which()).toEqual({ photos: ids('2024-08').slice(1) });
    expect(chosen.one()).toBe(best[1].id);

    // The list gets others while the server changes these.
    const meant = chosen.meant();
    server.on('GET /api/v1/photos', { photos: [best[2], ...photos['2024-07']], next: null });
    await list.refresh();
    expect([...best, photos['2024-07'][0]].map(({ id }) => meant(id))).toEqual([false, true, true, false]);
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

  it('stay chosen after a change as far as they still belong to the page, loaded or not', async () => {
    const [here, gone] = [photos['2024-09'][0], photos['2024-07'][0]];
    chosen.mark([here, gone], true);
    server.on('POST /api/v1/photos/within', status(500));
    await chosen.settle();
    expect(chosen.count).toBe(2);
    server.on('POST /api/v1/photos/within', { photos: [here.id] });
    await chosen.settle();
    expect(chosen.which()).toEqual({ photos: [here.id] });
    expect(list.present).toEqual([]);

    let answer = (_: object) => {};
    server.on('POST /api/v1/photos/within', () => new Promise((resolve) => (answer = resolve)));
    const late = chosen.settle();
    chosen.mark([photos['2024-08'][0]], true);
    answer({ photos: [] });
    await late;
    expect(chosen.which()).toEqual({ photos: [ids('2024-08')[0]] });

    chosen.all();
    server.on('POST /api/v1/photos/summary', { photos: 9, bytes: 1, tags: [], albums: [] });
    await chosen.settle();
    expect(chosen.count).toBe(9);
    server.on('POST /api/v1/photos/summary', { photos: 8, bytes: 1, tags: [], albums: [] });
    await chosen.settle();
    expect(chosen.count).toBe(0);
  });

  it('stay chosen when somebody has chosen them again before a late answer', async () => {
    const [back, gone] = [photos['2024-09'][0], photos['2024-07'][0]];
    chosen.mark([back, gone], true);
    let answer = (_: object) => {};
    server.on('POST /api/v1/photos/within', () => new Promise((resolve) => (answer = resolve)));
    const late = chosen.settle();
    // Undo has brought it back.
    chosen.mark([back], false);
    chosen.mark([back], true);
    answer({ photos: [] });
    await late;
    expect(chosen.which()).toEqual({ photos: [back.id] });
  });

  it('are none again after the last one is taken out', () => {
    chosen.all();
    for (const month of months) chosen.mark(photos[month], false);
    expect(chosen.everything).toBe(false);
    expect(chosen.count).toBe(0);
    expect(chosen.which()).toEqual({ photos: [] });
  });
});
