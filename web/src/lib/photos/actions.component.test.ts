import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { monthOfPhotos, summary } from '../../test/photos';
import { library, session as signedIn } from '../../test/fixtures';
import { folders } from '../folders/doing.svelte';
import { session } from '../session.svelte';
import { t } from '../text';
import { message } from '../ui/message.svelte';
import { act, download, only } from './actions';
import { most, type Outcome } from './changes';
import { Chosen } from './chosen.svelte';
import { PhotoList } from './list.svelte';

const changes = 'POST /api/v1/photos/changes';
const photos = monthOfPhotos('2024-07', 4);
const outcome = (more: Partial<Outcome>): Outcome =>
  ({ changed: 1, unchanged: 0, refused: [], refused_total: 0, pending: false, ...more });
const three = { which: () => ({ photos: photos.slice(0, 3).map(({ id }) => id) }), meant: () => (id: string) => photos.slice(0, 3).some((photo) => photo.id === id) };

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
    const back = vi.fn();
    expect(await act(list, { ...three, back }, [{ add_tags: ['new'] }, { remove_tags: ['old'] }], t.done.tags)).toBe(true);
    expect(message.text).toBe('Tags of 3 photos changed');

    server.on(changes, outcome({}));
    message.actions.find(({ label }) => label === 'Undo')!.run();
    await vi.waitFor(() => expect(message.text).toBe('Everything is as it was before.'));
    expect(server.calls(changes).slice(2).map(({ body }) => body)).toEqual([steps[1], steps[0]]);
    await vi.waitFor(() => expect(back).toHaveBeenCalledOnce());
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
    expect(message.text).toBe('1 photo moved to the trash. 2 photos could not be moved, because the gallery may only read that folder.');
  });

  it('says how far it is while it goes on, also when the connection breaks', async () => {
    let more!: ReadableStreamDefaultController<Uint8Array>;
    const say = (text: string) => more.enqueue(new TextEncoder().encode(text));
    server.on(changes, () => new Response(new ReadableStream({ start: (controller) => { more = controller; } }), { headers: { 'Content-Type': 'application/x-ndjson' } }));
    const first = act(list, three, [{ rating: 4 }], t.done.date);
    await vi.waitFor(() => expect(more).toBeTruthy());
    say('{"done":1000,"of":3000}\n{"done":2000,');
    await vi.waitFor(() => expect(message.text).toBe('1,000 of 3,000 photos done'));
    say('"of":3000}\n');
    await vi.waitFor(() => expect(message.share).toBeCloseTo(2 / 3));
    say(JSON.stringify(outcome({ changed: 3 })));
    more.close();
    expect(await first).toBe(true);
    expect([message.text, message.share]).toEqual(['Date of 3 photos changed', undefined]);

    const broken = act(list, three, [{ rating: 5 }], t.done.date);
    await vi.waitFor(() => expect(server.calls(changes)).toHaveLength(2));
    await vi.waitFor(() => say('{"done":1000,"of":3000}\n'));
    more.close();
    expect(await broken).toBe(false);
    expect(message.text).toMatch(/^The connection broke/);
  });

  it('says nothing more when it is done and nothing has to be said', async () => {
    server.on(changes, () => new Response(`{"done":1,"of":2}\n${JSON.stringify(outcome({ changed: 1 }))}\n`, { headers: { 'Content-Type': 'application/x-ndjson' } }));
    expect(await act(list, three, [{ favourite: true }])).toBe(true);
    expect([message.text, message.share]).toEqual(['', undefined]);
  });

  it('loads the photos again of which nobody knows whether they have changed', async () => {
    server.on(changes, () => new Response('{"done":1000,"of":3000}\n', { headers: { 'Content-Type': 'application/x-ndjson' } }));
    server.on('GET /api/v1/photos', { photos: photos.map((photo) => ({ ...photo, rating: 4 })), next: null });
    expect(await act(list, three, [{ rating: 4 }], t.done.date)).toBe(false);
    await vi.waitFor(() => expect(list.known(photos[0].id)?.rating).toBe(4));
  });

  it('has the folders counted again after a move that broke off', async () => {
    server.on(changes, () => new Response('{"done":1000,"of":3000}\n', { headers: { 'Content-Type': 'application/x-ndjson' } }));
    const before = folders.changes;
    expect(await act(list, three, [{ rating: 4 }], t.done.date)).toBe(false);
    expect(folders.changes).toBe(before);
    expect(await act(list, three, [{ move: { to: 'k', number: true } }], t.done.date)).toBe(false);
    expect(folders.changes).toBe(before + 1);
  });

  it('does not take an error at the end of a long change for its result', async () => {
    server.on(changes, () => new Response('{"done":1000,"of":3000}\n{"error":{"code":"internal_error","message":"the request could not be completed"}}\n', { headers: { 'Content-Type': 'application/x-ndjson' } }));
    const before = server.calls('GET /api/v1/photos/months').length;
    expect(await act(list, three, [{ rating: 4 }], t.done.date)).toBe(false);
    expect(message.text).toBe('This stopped before the end, so some photos may already be changed.');
    await vi.waitFor(() => expect(server.calls('GET /api/v1/photos/months').length).toBeGreaterThan(before));
  });

  it('says that an earlier download has to finish first', async () => {
    server.on('POST /api/v1/photos/archive', status(409, { error: { code: 'archive_running', message: '' } }));
    await download(three);
    expect(message.text).toBe('One download is still running. Start this one when it has finished.');
  });

  it('says which photos a download will not have', async () => {
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    server.on('POST /api/v1/photos/archive', { address: '/zip', photos: 3, unavailable: 2 });
    await download(three);
    expect(message.text).toMatch(/^The folder of 2 of these 3 photos is not available now/);
    server.on('POST /api/v1/photos/archive', { photos: 3, unavailable: 3 });
    await download(three);
    expect(message.text).toBe('The folder with these photos is not available now, so they cannot be downloaded.');
    server.on('POST /api/v1/photos/archive', { photos: 3, place_withheld: 3 });
    await download(three);
    expect(message.text).toBe('You cannot download these files, because they say exactly where the photos were taken.');
    server.on('POST /api/v1/photos/archive', { photos: 3, unavailable: 1, place_withheld: 2 });
    await download(three);
    expect(message.text).toMatch(/not available now \(1\).*exactly where the photos were taken \(2\)/);
    expect(click).toHaveBeenCalledOnce();
    server.on('POST /api/v1/photos/archive', { address: '/zip', photos: 3, place_withheld: 1 });
    await download(three);
    expect(message.text).toMatch(/^The download is without 1 of these 3 photos/);
    expect(click).toHaveBeenCalledTimes(2);
    click.mockRestore();
  });

  it('asks before it fetches a file that somebody may not have', async () => {
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    const [photo] = photos;
    const details = `GET /api/v1/photos/${encodeURIComponent(photo.id)}`;
    server.on(details, { photo, may: { download: false, no_download: 'place_withheld' } });
    session.signedIn(signedIn({ memberships: [{ ...library, location_precision: 'coarse' }] }));
    await download(only(photo));
    expect(message.text).toBe('You cannot download this file, because it says exactly where the photo was taken.');
    expect(click).not.toHaveBeenCalled();
    session.signedIn(signedIn());
    await download(only(photo));
    expect(click).toHaveBeenCalledOnce();
    expect(server.calls(details)).toHaveLength(1);
    click.mockRestore();
  });

  it('does not wait for ever when something between it and the server has gone quiet', async () => {
    let more!: ReadableStreamDefaultController<Uint8Array>;
    server.on(changes, () => new Response(new ReadableStream({ start: (controller) => { more = controller; } }), { headers: { 'Content-Type': 'application/x-ndjson' } }));
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const quiet = act(list, three, [{ rating: 4 }], t.done.date);
      await vi.waitFor(() => expect(more).toBeTruthy());
      more.enqueue(new TextEncoder().encode('{"done":1000,"of":3000}\n'));
      await vi.waitFor(() => expect(message.share).toBeCloseTo(1 / 3));
      await vi.advanceTimersByTimeAsync(30_000);
      expect(message.share).toBeCloseTo(1 / 3);
      await vi.advanceTimersByTimeAsync(20_000);
      expect(await quiet).toBe(false);
      expect(message.text).toMatch(/^The connection broke/);
    } finally {
      vi.useRealTimers();
    }
  });

  it('changes nothing on the page when the server has not done it', async () => {
    server.on(changes, status(500));
    expect(await act(list, only(photos[0]), [{ trash: true }], t.done.trash)).toBe(false);
    expect(list.present).toHaveLength(4);
    expect(message.text).toBe(t.done.problem);

    server.on(changes, status(409, { error: { code: 'other_number', message: '' }, photos: 5 }));
    await act(list, { which: () => ({ selection: { all: [] }, expected: 4 }), meant: () => () => true }, [{ favourite: true }]);
    expect(message.text).toBe(t.done.otherNumber);
  });

  it('is about the photos that were chosen then, not about those that somebody chooses in the meantime', async () => {
    server.on('GET /api/v1/photos/months', () => new Promise(() => {}));
    const chosen = new Chosen(list);
    chosen.mark([photos[0]], true);
    server.on(changes, () => {
      chosen.mark([photos[1]], true);
      return outcome({});
    });
    await act(list, chosen, [{ favourite: true }]);
    expect(photos.map(({ id }) => list.known(id)?.favourite)).toEqual([true, false, false, false]);

    chosen.all();
    chosen.mark([photos[3]], false);
    server.on(changes, () => {
      chosen.clear();
      return outcome({ changed: 3 });
    });
    await act(list, chosen, [{ rating: 4 }]);
    expect(photos.map(({ id }) => list.known(id)?.rating)).toEqual([4, 4, 4, photos[3].rating]);
  });

  it('does not lead back if the way back fails or is only half of it', async () => {
    for (const answer of [status(500), outcome({ changed: 0, refused_total: 1, refused: [{ id: photos[0].id, reason: 'read_only' }] })]) {
      const back = vi.fn();
      server.on(changes, outcome({ undo: [{ photos: [photos[0].id], change: { restore: true } }] }));
      await act(list, { ...only(photos[0]), back }, [{ trash: true }], t.done.trash);
      server.on(changes, answer);
      const again = server.calls('GET /api/v1/photos/months').length;
      message.actions.find(({ label }) => label === 'Undo')!.run();
      await vi.waitFor(() => expect(message.text).toBe(t.done.undoProblem));
      await vi.waitFor(() => expect(server.calls('GET /api/v1/photos/months').length).toBeGreaterThan(again));
      await new Promise((resolve) => setTimeout(resolve));
      expect(back).not.toHaveBeenCalled();
    }
  });

  it('has not worked if the server refuses all of it', async () => {
    server.on(changes, outcome({ changed: 0, refused_total: 1, refused: [{ id: photos[0].id, reason: 'read_only' }] }));
    expect(await act(list, only(photos[0]), [{ trash: true }], t.done.trash)).toBe(false);
    expect(list.present).toHaveLength(4);
  });

  it('leads back from what has worked before something failed', async () => {
    const step = { photos: ['a'], change: { remove_tags: ['new'] } };
    let sent = 0;
    server.on(changes, () => (sent++ ? status(500) : outcome({ changed: 3, undo: [step] })));
    expect(await act(list, three, [{ add_tags: ['new'] }, { remove_tags: ['old'] }], t.done.tags)).toBe(false);
    expect(message.text).toBe(t.done.partly);

    server.on(changes, outcome({}));
    message.actions.find(({ label }) => label === 'Undo')!.run();
    await vi.waitFor(() => expect(message.text).toBe('Everything is as it was before.'));
    expect(server.calls(changes).at(-1)?.body).toEqual(step);
  });

  it('does not send more photos than the server takes', async () => {
    const many = { which: () => ({ photos: Array.from({ length: most + 1 }, String) }), meant: () => () => true };
    expect(await act(list, many, [{ favourite: true }])).toBe(false);
    expect(server.calls(changes)).toHaveLength(0);
    expect(message.text).toContain('No more than 10,000 photos');
  });
});
