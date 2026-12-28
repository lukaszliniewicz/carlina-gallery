import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { monthOfPhotos, summary } from '../../test/photos';
import { t } from '../text';
import { message } from '../ui/message.svelte';
import { act, only } from './actions';
import { most, type Outcome } from './changes';
import { PhotoList } from './list.svelte';

const changes = 'POST /api/v1/photos/changes';
const photos = monthOfPhotos('2024-07', 4);
const outcome = (more: Partial<Outcome>): Outcome =>
  ({ changed: 1, unchanged: 0, refused: [], refused_total: 0, pending: false, ...more });
const three = { which: () => ({ photos: photos.slice(0, 3).map(({ id }) => id) }), has: (id: string) => photos.slice(0, 3).some((photo) => photo.id === id) };

let server: ReturnType<typeof fakeServer>;
let list: PhotoList;

beforeEach(async () => {
  message.close();
  server = fakeServer({
    'GET /api/v1/photos/months': { months: [summary('2024-07', photos)], undated: { photos: 0, width: 0 } },
    'GET /api/v1/photos': { photos, next: null }
  });
  list = new PhotoList({});
  await list.refresh();
  list.want(list.blocks);
  await vi.waitFor(() => expect(list.present).toHaveLength(4));
  return () => list.close();
});

describe('doing something with photos', () => {
  it('shows it at once, and leads back in the reverse order', async () => {
    const steps = [{ photos: ['a'], change: { remove_tags: ['new'] } }, { photos: ['b'], change: { add_tags: ['old'] } }];
    let sent = 0;
    server.on(changes, () => outcome({ changed: 3, undo: [steps[sent++]] }));
    expect(await act(list, three, [{ add_tags: ['new'] }, { remove_tags: ['old'] }], t.done.tags)).toBe(true);
    expect(message.text).toBe('Tags of 3 photos changed');

    server.on(changes, outcome({}));
    message.actions.find(({ label }) => label === 'Undo')!.run();
    await vi.waitFor(() => expect(message.text).toBe('Everything is as it was before.'));
    expect(server.calls(changes).slice(2).map(({ body }) => body)).toEqual([steps[1], steps[0]]);
  });

  it('takes away only what has really gone, and says why the rest stayed', async () => {
    const [first, second, third] = photos;
    const leave = vi.fn();
    server.on(changes, outcome({ changed: 1, refused_total: 2, refused: [{ id: second.id, reason: 'read_only' }, { id: third.id, reason: 'read_only' }] }));
    // The numbers of the months come later than the answer.
    server.on('GET /api/v1/photos/months', () => new Promise(() => {}));
    await act(list, { ...three, leave }, [{ trash: true }], t.done.trash);
    expect(list.present.map(({ id }) => id)).toEqual(photos.slice(1).map(({ id }) => id));
    expect(first.id).not.toBe(second.id);
    expect(leave).toHaveBeenCalledOnce();
    expect(message.text).toBe('1 photo moved to the trash. 2 photos stayed where they are, because the gallery may only read that folder.');
  });

  it('changes nothing on the page when the server has not done it', async () => {
    server.on(changes, status(500));
    expect(await act(list, only(photos[0]), [{ trash: true }], t.done.trash)).toBe(false);
    expect(list.present).toHaveLength(4);
    expect(message.text).toBe(t.done.problem);

    server.on(changes, status(409, { error: { code: 'other_number', message: '' }, photos: 5 }));
    await act(list, { which: () => ({ selection: { all: [] }, expected: 4 }), has: () => true }, [{ favourite: true }]);
    expect(message.text).toBe(t.done.otherNumber);
  });

  it('does not send more photos than the server takes', async () => {
    const many = { which: () => ({ photos: Array.from({ length: most + 1 }, String) }), has: () => true };
    expect(await act(list, many, [{ favourite: true }])).toBe(false);
    expect(server.calls(changes)).toHaveLength(0);
    expect(message.text).toContain('No more than 10,000 photos');
  });
});
