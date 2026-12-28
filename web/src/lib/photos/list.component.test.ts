import { beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { fakeServer, status, type RecordedRequest } from '../../test/fake-server';
import { monthOfPhotos, summary } from '../../test/photos';
import type { Photo } from './api';
import { blocksOf, PhotoList } from './list.svelte';
import { anchorAt, arrange, between, find, monthAt, topOf } from './places';
import { frameFor } from './wall';

let library: Record<string, Photo[]>;
let server: ReturnType<typeof fakeServer>;

beforeEach(() => {
  library = {
    '2026-12': monthOfPhotos('2026-12', 90), '2026-11': monthOfPhotos('2026-11', 3), '2026-08': monthOfPhotos('2026-08', 5),
    '2025-07': monthOfPhotos('2025-07', 700, 60), none: monthOfPhotos('none', 12)
  };
  server = fakeServer({
    'GET /api/v1/photos/months': () => {
      const { none, ...months } = library;
      const undated = summary('none', none ?? []);
      return { months: Object.entries(months).map(([month, photos]) => summary(month, photos)), undated: { photos: undated.photos, width: undated.width } };
    },
    'GET /api/v1/photos': ({ query }: RecordedRequest) => {
      const photos = library[query.get('month')!];
      const from = Number(query.get('after') ?? 0);
      const until = from + Number(query.get('limit'));
      return { photos: photos.slice(from, until), next: until < photos.length ? String(until) : null, previous: null };
    }
  });
});

const dateOf = ({ taken }: Photo) => taken?.slice(0, 10) ?? '';
const frame = frameFor(1100);
const places = (list: PhotoList) => arrange(list, frame, dateOf);

async function opened(...blocks: number[]) {
  const list = new PhotoList({ selection: { favourite: 'mine' } });
  await list.refresh();
  list.want(blocks.map((index) => list.blocks[index]));
  await vi.waitFor(() => expect(blocks.every((index) => list.photosOf(list.blocks[index]))).toBe(true));
  return list;
}

describe('list of photos', () => {
  it('puts months with few photos together', () => {
    const month = (name: string, photos: number) => ({ month: name, photos, days: 1, width: photos });
    const blocks = blocksOf([month('2026-12', 5), month('2026-11', 500), month('2026-10', 3), month('2026-09', 20), month('none', 2)]);
    expect(blocks.map(({ months }) => months.map(({ month: name }) => name))).toEqual([
      ['2026-12'], ['2026-11', '2026-10', '2026-09'], ['none']
    ]);
    expect(blocks[1]).toMatchObject({ photos: 523, days: 3, width: 523 });
  });

  it('can run the other way round, and still ends with the photos without a date', async () => {
    const list = new PhotoList({ oldestFirst: true });
    await list.refresh();
    expect(list.blocks.map(({ months }) => months.map(({ month }) => month))).toEqual([['2025-07'], ['2026-08', '2026-11', '2026-12'], ['none']]);
    list.want([list.blocks[1]]);
    await vi.waitFor(() => expect(list.photosOf(list.blocks[1])).toBeTruthy());
    const taken = list.photosOf(list.blocks[1])!.map((photo) => photo.taken!);
    expect(taken).toEqual(taken.toSorted());
    // The month after one that is gone takes its place.
    expect(find(places(list), { month: '2025-12', share: 0 }, true)).toBe(places(list)[1].top);
  });

  it('knows how many photos there are, and loads only the months that are wanted', async () => {
    const list = await opened(1);
    expect(list.total).toBe(810);
    expect(list.photosOf(list.blocks[1])).toHaveLength(700);
    expect(list.photosOf(list.blocks[0])).toBeUndefined();
    const asked = server.calls('GET /api/v1/photos').map(({ query }) => query);
    expect(asked.map((query) => query.get('month')).toSorted()).toEqual(['2025-07', '2025-07']);
    expect(asked.every((query) => query.get('selection') === '{"favourite":"mine"}')).toBe(true);
  });

  it('notices new photos and loads only the months again that have changed', async () => {
    const list = await opened(0, 1);
    const before = server.calls('GET /api/v1/photos').length;
    await list.refresh();
    expect(server.calls('GET /api/v1/photos')).toHaveLength(before);

    library['2026-12'] = [...monthOfPhotos('2026-12', 1).map((photo) => ({ ...photo, id: 'new' })), ...library['2026-12']];
    delete library.none;
    await list.refresh();
    expect(list.photosOf(list.blocks[0])![0].id).toBe('new');
    expect(list.blocks.map(({ key }) => key)).toEqual(['2026-08', '2025-07']);
    expect(server.calls('GET /api/v1/photos')).toHaveLength(before + 1);
  });

  it('has no months when the best ones come first, and asks only once', async () => {
    const list = new PhotoList({ selection: { meaning: 'boats', best: 500 }, sort: 'meaning' });
    server.on('GET /api/v1/photos', { photos: library['2026-08'].toReversed(), next: null, unprepared: 12 });
    await list.refresh();
    expect(list.total).toBe(5);
    expect(list.unprepared).toBe(12);
    expect(list.photosOf(list.blocks[0])!.map(({ id }) => id)).toEqual(library['2026-08'].toReversed().map(({ id }) => id));
    expect(list.around(library['2026-08'][4].id, 2)!.after).toHaveLength(2);
    list.want(list.blocks);
    expect(server.requests.map(({ path, query }) => [path, query.get('sort'), query.get('month')])).toEqual([['/api/v1/photos', 'meaning', null]]);

    server.on('GET /api/v1/photos', status(503, { error: { code: 'search_unavailable', message: 'the model does not answer' } }));
    await list.refresh();
    expect(list.problem).toBe('meaning');
    expect(list.total).toBe(5);
  });

  it('keeps the answer to the last question when an earlier one comes later', async () => {
    const [photo] = monthOfPhotos('2026-07', 1);
    const answers: ((favourite: boolean) => void)[] = [];
    server.on('GET /api/v1/photos', () => new Promise((resolve) => answers.push((favourite) => resolve({ photos: [{ ...photo, favourite }], next: null }))));
    const list = new PhotoList({ selection: { meaning: 'boats', best: 500 }, sort: 'meaning' });
    const both = [list.refresh(), list.refresh()];
    answers[1](false);
    await both[1];
    answers[0](true);
    await both[0];
    expect(list.known(photo.id)?.favourite).toBe(false);
    expect(list.problem).toBe('');
    list.close();
  });

  it('says when the photos cannot be loaded, and tries again', async () => {
    const list = await opened();
    server.on('GET /api/v1/photos', status(503));
    vi.useFakeTimers();
    list.want([list.blocks[2]]);
    await vi.waitFor(() => expect(list.problem).toBe('load'));
    server.on('GET /api/v1/photos', { photos: library.none, next: null, previous: null });
    await vi.advanceTimersByTimeAsync(5000);
    expect(list.photosOf(list.blocks[2])).toHaveLength(12);
    expect(list.problem).toBe('');
    vi.useRealTimers();
  });
});

describe('a month that has changed', () => {
  it('is loaded again until that has worked', async () => {
    const list = await opened(0);
    vi.useFakeTimers();
    onTestFinished(() => void vi.useRealTimers());
    const photos = server.answer('GET /api/v1/photos');
    server.on('GET /api/v1/photos', status(503));
    library['2026-12'] = [{ ...library['2026-12'][0], id: 'new' }, ...library['2026-12']];
    await list.refresh();
    expect([list.photosOf(list.blocks[0])!.length, Boolean(list.problem)]).toEqual([98, true]);
    server.on('GET /api/v1/photos', photos);
    await vi.advanceTimersByTimeAsync(5000);
    expect([list.photosOf(list.blocks[0])!.length, Boolean(list.problem)]).toEqual([99, false]);
  });
});

describe('places in the timeline', () => {
  it('finds a photo in a row with days of two months, also after one of them has got a block of its own', async () => {
    library = { '2026-12': monthOfPhotos('2026-12', 1), '2026-11': monthOfPhotos('2026-11', 1) };
    const list = await opened(0);
    const anchor = anchorAt(places(list), 44)!;
    expect(anchor).toMatchObject({ month: '2026-12', photo: '2026-12/0' });
    library['2026-11'] = monthOfPhotos('2026-11', 40);
    await list.refresh();
    list.want(list.blocks);
    await vi.waitFor(() => expect(list.blocks.length === 2 && list.blocks.every((block) => list.photosOf(block))).toBe(true));
    expect(find(places(list), anchor)).toBe(44);
  });

  it('finds a photo again after the photos above it have been loaded', async () => {
    const list = await opened(1);
    const before = places(list);
    const photo = topOf(before, '2025-07/300')!;
    const anchor = anchorAt(before, photo.top + 20)!;
    expect(anchor).toMatchObject({ month: '2025-07' });

    list.want(list.blocks);
    await vi.waitFor(() => expect(list.photosOf(list.blocks[0])).toBeTruthy());
    const after = places(list);
    expect(after[0].height).not.toBe(before[0].height);
    const at = find(after, anchor);
    expect(anchorAt(after, at)?.photo).toBe(anchor.photo);
    expect(at - topOf(after, anchor.photo!)!.top).toBeCloseTo(photo.top + 20 - topOf(before, anchor.photo!)!.top);
  });

  it('keeps the month when the photos were not loaded yet, or are gone', async () => {
    const list = await opened();
    const before = places(list);
    const summer = before[1].top + before[1].height * 0.6;
    expect(monthAt(before, summer)).toBe('2025-07');
    const anchor = anchorAt(before, summer)!;
    expect(anchor.photo).toBeUndefined();
    list.want([list.blocks[1]]);
    await vi.waitFor(() => expect(list.photosOf(list.blocks[1])).toBeTruthy());
    expect(monthAt(places(list), find(places(list), anchor))).toBe('2025-07');

    delete library['2025-07'];
    await list.refresh();
    expect(monthAt(places(list), find(places(list), { month: '2025-07', share: 0 }))).toBe('none');
  });

  it('draws only what is near the screen', async () => {
    const list = await opened(0, 1, 2);
    const all = places(list);
    const height = all.at(-1)!.top + all.at(-1)!.height;
    const seen = new Set<string>();
    for (let from = 0; from < height; from += 800) {
      const shown = between(all, from, from + 800).flatMap(({ place, days }) => days.flatMap((day) => day.tiles.map((tile) => ({ tile, top: place.top + day.top + tile.top }))));
      expect(shown.length).toBeLessThan(60);
      for (const { tile, top } of shown) {
        expect(top + tile.height >= from && top <= from + 800).toBe(true);
        seen.add(tile.photo.id);
      }
    }
    expect(seen.size).toBe(810);
  });
});
