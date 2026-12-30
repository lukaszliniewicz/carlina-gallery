import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { fakeServer, status, type RecordedRequest } from '../../test/fake-server';
import { library, session as signedIn } from '../../test/fixtures';
import { monthOfPhotos } from '../../test/photos';
import type { Which } from '../photos/changes';
import { session } from '../session.svelte';
import { message } from '../ui/message.svelte';
import type { Entry, Order } from './api';
import Proposals from './Proposals.svelte';
import Queue from './Queue.svelte';
import Results from './Results.svelte';
import Start from './Start.svelte';

const photos = monthOfPhotos('2026-07', 3);
const entry = (more: Partial<Entry> = {}): Entry => ({
  id: 'a', name: 'Tatra', selection: {}, details: ['caption'], writer: 'programs', language: 'en', facts: [], size: 'medium', trial: null, live: false,
  again: false, state: 'running', photos: 5000, done: 1200, skipped: 30, failed: 4, working: [], by: { id: 'u', name: 'Ada' }, may: { change: true }, ...more
});
const writers = [
  { provider: 'home', name: 'Ollama', models: ['org/model'], allowed: { [library.library_id]: true } },
  { provider: 'far', name: 'Vertex', models: ['flash'], allowed: { [library.library_id]: false } }
];

let server: ReturnType<typeof fakeServer>;

beforeEach(() => {
  session.signedIn(signedIn());
  // The test environment does not know how to show dialogs.
  HTMLDialogElement.prototype.showModal = function () { this.open = true; };
  server = fakeServer({
    'GET /api/v1/queue/tags': { tags: [] },
    'GET /api/v1/queue': { entries: [entry()], writers },
    'POST /api/v1/queue': ({ body }: RecordedRequest) => ('expected' in (body as object) ? entry(body as Order) : { photos: 300, finished: 40, samples: [] }),
    'POST /api/v1/previews/requests': { photos: [] }
  });
});

describe('an order', () => {
  const open = (which: Which = { selection: { album: 'hel' }, expected: 300 }) => {
    const onstarted = vi.fn();
    render(Start, { which, title: 'Hel 2026', onstarted, onclose: vi.fn() });
    return { onstarted, user: userEvent.setup() };
  };
  const started = () => server.calls('POST /api/v1/queue').map(({ body }) => body as Order & { expected?: number }).filter((body) => 'expected' in body);

  it('says what it means before it begins, with a trial for many photos', async () => {
    const { user, onstarted } = open();
    expect(await screen.findByRole('heading', { name: 'Describe 300 photos' })).toBeTruthy();
    expect(screen.getByText('40 photos already have this and are left out.')).toBeTruthy();
    const asked = server.calls('POST /api/v1/queue').length;
    await user.type(screen.getByRole('textbox', { name: 'Name' }), ', once more');
    await user.click(screen.getByRole('checkbox', { name: 'Text in the photo' }));
    await waitFor(() => expect(server.calls('POST /api/v1/queue')).toHaveLength(asked + 1));

    await screen.findByRole('option', { name: 'org/model, Ollama' });
    await user.selectOptions(screen.getByRole('combobox', { name: 'Who writes it?' }), 'org/model, Ollama');
    await user.click(screen.getByRole('button', { name: 'Start' }));
    await waitFor(() => expect(onstarted).toHaveBeenCalledOnce());
    expect(started()).toEqual([{
      name: 'Hel 2026, once more', selection: { album: 'hel' }, details: ['caption', 'tags', 'text'], writer: { provider: 'home', model: 'org/model' }, language: 'en',
      facts: ['date', 'place'], size: 'medium', trial: 50, live: false, again: false, expected: 300
    }]);
  });

  it('sends nothing to a provider that the owner has not allowed', async () => {
    const { user } = open();
    await screen.findByRole('option', { name: 'flash, Vertex' });
    await user.selectOptions(screen.getByRole('combobox', { name: 'Who writes it?' }), 'flash, Vertex');
    expect(screen.getByText(/may not get photos of your library yet/)).toBeTruthy();
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Start' }).disabled).toBe(true);
  });

  it('for a few chosen photos has no trial, and asks again when their number has changed', async () => {
    server.on('POST /api/v1/queue', ({ body }: RecordedRequest) => ('expected' in (body as object)
      ? status(409, { error: { code: 'other_number', message: 'there are other photos now' } }) : { photos: 2, finished: 0, samples: [] }));
    const { user, onstarted } = open({ photos: ['a', 'b'] });
    await screen.findByRole('heading', { name: 'Describe 2 photos' });
    expect(screen.queryByRole('checkbox', { name: /^Try it/ })).toBeNull();
    expect(screen.queryByRole('checkbox', { name: /added later/ })).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Start' }));
    expect((await screen.findByRole('alert')).textContent).toContain('The number of photos has changed');
    expect(started()[0]).toMatchObject({ selection: { photos: ['a', 'b'] }, trial: null, expected: 2 });
    expect(onstarted).not.toHaveBeenCalled();
  });
});

describe('an order that changes', () => {
  const estimates = (counts: Record<string, unknown>) => ({ body }: RecordedRequest) =>
    ('expected' in (body as object) ? entry(body as Order) : counts[(body as Order).details.join()]);
  const open = () => {
    const [onstarted, onclose] = [vi.fn(), vi.fn()];
    return { ...render(Start, { which: { selection: {}, expected: 300 }, title: 'Hel 2026', onstarted, onclose }), onstarted, user: userEvent.setup() };
  };

  it('waits until it is known how many photos are left', async () => {
    const { promise, resolve } = Promise.withResolvers<unknown>();
    server.on('POST /api/v1/queue', estimates({ 'caption,tags': { photos: 300, finished: 290, samples: [] }, 'caption,tags,text': promise }));
    const { user } = open();
    const start = screen.getByRole<HTMLButtonElement>('button', { name: 'Start' });
    await waitFor(() => expect(start.disabled).toBe(false));
    await user.click(screen.getByRole('checkbox', { name: 'Text in the photo' }));
    expect(start.disabled).toBe(true);
    resolve({ photos: 300, finished: 0, samples: [] });
    expect(await screen.findByRole('checkbox', { name: /^Try it/ })).toBeTruthy();
    await waitFor(() => expect(start.disabled).toBe(false));
  });

  it('counts what is chosen now when the number has changed', async () => {
    let refuse = (_: unknown) => {};
    let count = (_: unknown) => {};
    let refused = false;
    server.on('POST /api/v1/queue', ({ body }: RecordedRequest) => {
      if ('expected' in (body as object)) return new Promise((resolve) => (refuse = resolve));
      if (refused) return new Promise((resolve) => (count = resolve));
      return { photos: (body as Order).details.includes('text') ? 7 : 5, finished: 0, samples: [] };
    });
    const { user } = open();
    const start = screen.getByRole<HTMLButtonElement>('button', { name: 'Start' });
    await waitFor(() => expect(start.disabled).toBe(false));
    await user.click(start);
    await user.click(screen.getByRole('checkbox', { name: 'Text in the photo' }));
    expect(await screen.findByRole('heading', { name: 'Describe 7 photos' })).toBeTruthy();
    refused = true;
    const asked = server.calls('POST /api/v1/queue').length;
    refuse(status(409, { error: { code: 'other_number', message: 'there are other photos now' } }));
    expect((await screen.findByRole('alert')).textContent).toContain('The number of photos has changed');
    await waitFor(() => expect(server.calls('POST /api/v1/queue').length).toBeGreaterThan(asked));
    expect(start.disabled).toBe(true);
    count({ photos: 9, finished: 0, samples: [] });
    expect(await screen.findByRole('heading', { name: 'Describe 9 photos' })).toBeTruthy();
    await waitFor(() => expect(start.disabled).toBe(false));
    await user.click(start);
    expect(server.calls('POST /api/v1/queue').at(-1)!.body).toMatchObject({ expected: 9 });
  });

  it('counts again by itself if the server did not answer', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    onTestFinished(() => void vi.useRealTimers());
    server.on('POST /api/v1/queue', status(503));
    open();
    expect((await screen.findByRole('alert')).textContent).toContain('tries again by itself');
    server.on('POST /api/v1/queue', { photos: 5, finished: 0, samples: [] });
    await vi.advanceTimersByTimeAsync(5100);
    expect(await screen.findByRole('heading', { name: 'Describe 5 photos' })).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('leaves the page alone when somebody has closed the dialog meanwhile', async () => {
    const { promise, resolve } = Promise.withResolvers<unknown>();
    server.on('POST /api/v1/queue', ({ body }: RecordedRequest) => ('expected' in (body as object) ? promise : { photos: 3, finished: 0, samples: [] }));
    const { user, onstarted, unmount } = open();
    const start = screen.getByRole<HTMLButtonElement>('button', { name: 'Start' });
    await waitFor(() => expect(start.disabled).toBe(false));
    await user.click(start);
    unmount();
    resolve(entry());
    await waitFor(() => expect(message.text).toContain('Tatra'));
    expect(onstarted).not.toHaveBeenCalled();
  });
});

describe('the queue', () => {
  const only = async (more: Partial<Entry>) => {
    server.on('GET /api/v1/queue', { entries: [entry(more)], writers });
    render(Queue);
    return within(await screen.findByRole('listitem', { name: 'Tatra' }));
  };

  it('says how far it is and who is at work, and can be paused', async () => {
    const user = userEvent.setup();
    const item = await only({ minutes_left: 340, working: [{ model: 'Haiku', program: 'Claude', photos: 8 }] });
    expect(item.getByText('1,200 of 5,000 photos described, 30 left out, 4 did not work, about 6 hours left')).toBeTruthy();
    expect(item.getByText('Haiku is at work in “Claude”.')).toBeTruthy();
    server.on('PATCH /api/v1/queue/a', entry({ state: 'paused' }));
    server.on('GET /api/v1/queue', { entries: [entry({ state: 'paused' })], writers });
    await user.click(item.getByRole('button', { name: 'Pause' }));
    expect(await item.findByRole('button', { name: 'Go on' })).toBeTruthy();
    expect(server.calls('PATCH /api/v1/queue/a')[0].body).toEqual({ state: 'paused' });
  });

  it('does not go back to an older answer', async () => {
    const user = userEvent.setup();
    const { promise, resolve } = Promise.withResolvers<unknown>();
    vi.useFakeTimers({ toFake: ['setInterval'] });
    try {
      const item = await only({});
      server.on('GET /api/v1/queue', () => promise);
      await vi.advanceTimersByTimeAsync(5000);
      server.on('PATCH /api/v1/queue/a', entry({ state: 'paused' }));
      server.on('GET /api/v1/queue', { entries: [entry({ state: 'paused' })], writers });
      await user.click(item.getByRole('button', { name: 'Pause' }));
      expect(await item.findByRole('button', { name: 'Go on' })).toBeTruthy();
      resolve({ entries: [entry()], writers });
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(item.queryByRole('button', { name: 'Pause' })).toBeNull();
      expect(server.calls('GET /api/v1/queue')).toHaveLength(3);
    } finally {
      vi.useRealTimers();
    }
  });

  it('waits after a trial until somebody has looked at it', async () => {
    const user = userEvent.setup();
    const item = await only({ trial: 50, done: 48, skipped: 2, failed: 0 });
    expect(item.getByText(/let the other 4,950 photos follow/)).toBeTruthy();
    expect(item.getByRole('link', { name: 'Results' }).getAttribute('href')).toBe('/settings/descriptions/a');
    server.on('PATCH /api/v1/queue/a', entry());
    await user.click(item.getByRole('button', { name: 'Go on with the others' }));
    await waitFor(() => expect(server.calls('PATCH /api/v1/queue/a')[0]?.body).toEqual({ trial: null }));
  });

  it('asks what becomes of the results when something is removed', async () => {
    const user = userEvent.setup();
    const item = await only({});
    server.on('DELETE /api/v1/queue/a', status(204));
    await user.click(item.getByRole('button', { name: 'Remove' }));
    await user.click(screen.getByRole('button', { name: 'Remove what is written too' }));
    await waitFor(() => expect(server.calls('DELETE /api/v1/queue/a')[0]?.query.get('results')).toBe('discard'));
  });

  it('does not propose a tag again that somebody has decided about', async () => {
    const user = userEvent.setup();
    const [kite, ship] = [{ name: 'kite', photos: 12, samples: [] }, { name: 'ship', photos: 3, samples: [] }];
    const { promise, resolve } = Promise.withResolvers<unknown>();
    vi.useFakeTimers({ toFake: ['setInterval'] });
    try {
      server.on('GET /api/v1/queue/tags', { tags: [kite, ship] });
      server.on('POST /api/v1/queue/tags', status(204));
      const page = render(Proposals, { results: 1 });
      await screen.findByText('kite');
      server.on('GET /api/v1/queue/tags', () => promise);
      await page.rerender({ results: 2 });
      await vi.advanceTimersByTimeAsync(60_000);
      await user.click(screen.getByRole('button', { name: 'Add kite to the tags' }));
      await waitFor(() => expect(screen.queryByText('kite')).toBeNull());
      resolve({ tags: [kite, ship] });
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(screen.queryByText('kite')).toBeNull();
      server.on('GET /api/v1/queue/tags', { tags: [ship, { ...kite, name: 'sail' }] });
      await vi.advanceTimersByTimeAsync(60_000);
      expect(await screen.findByText('sail')).toBeTruthy();
      expect(server.calls('GET /api/v1/queue/tags')).toHaveLength(3);
    } finally {
      vi.useRealTimers();
    }
  });

  it('lets a person decide about tags that were proposed', async () => {
    const user = userEvent.setup();
    server.on('GET /api/v1/queue', { entries: [], writers });
    server.on('GET /api/v1/queue/tags', { tags: [{ name: 'kite', photos: 12, samples: photos }, { name: 'ship', photos: 3, samples: [] }] });
    server.on('GET /api/v1/photos/suggestions', { suggestions: [{ kind: 'tag', label: 'Boat', condition: { tag: 'b' }, photos: 80 }] });
    server.on('POST /api/v1/queue/tags', status(204));
    render(Queue);
    await user.click(await screen.findByRole('button', { name: 'Add kite to the tags' }));
    await waitFor(() => expect(screen.queryByText('kite')).toBeNull());
    await user.click(screen.getByRole('button', { name: 'Use another tag for ship' }));
    await user.click(await screen.findByRole('button', { name: 'Boat' }));
    await waitFor(() => expect(server.calls('POST /api/v1/queue/tags').map(({ body }) => body)).toEqual([{ name: 'kite', as: 'new' }, { name: 'ship', as: { tag: 'b' } }]));
  });
});

describe('results', () => {
  it('belong to what is chosen, whichever answer comes last, and come once', async () => {
    const user = userEvent.setup();
    const result = (index: number, caption: string, state = 'done') => ({ photo: photos[index], state, caption, tags: [], proposed: [], landmarks: [] });
    const { promise, resolve } = Promise.withResolvers<unknown>();
    server.on('GET /api/v1/queue/a/photos', ({ query }: RecordedRequest) =>
      query.get('state') === 'failed' ? { photos: [result(2, 'A blurred one', 'failed')] } : query.get('after') ? promise : { photos: [result(0, 'A kite')], next: 'n' });
    render(Results, { id: 'a' });
    expect(await screen.findByText('A kite')).toBeTruthy();
    await user.click(await screen.findByRole('button', { name: 'Described 1,200' }));
    expect(screen.getByText('A kite')).toBeTruthy();

    const more = screen.getByRole<HTMLButtonElement>('button', { name: 'Show more' });
    await user.click(more);
    expect(more.disabled).toBe(true);
    await user.click(more);
    await user.click(screen.getByRole('button', { name: 'Did not work 4' }));
    expect(await screen.findByText('A blurred one')).toBeTruthy();
    resolve({ photos: [result(1, 'A boat')], next: 'm' });
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByText('A boat')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Show more' })).toBeNull();
    expect(server.calls('GET /api/v1/queue/a/photos')).toHaveLength(3);
  });

  it('show what was written, and let photos that did not work be tried again', async () => {
    const user = userEvent.setup();
    const [photo, other] = photos;
    server.on('GET /api/v1/queue/a/photos', ({ query }: RecordedRequest) => ({
      photos: query.get('state') === 'done'
        ? [{ photo, state: 'done', caption: 'A kite above the beach', tags: [{ id: 'b', name: 'Beach' }], proposed: ['kite'], landmarks: [], model: 'Haiku', at: '2026-12-26T10:00:00Z' }]
        : [{ photo: other, state: 'failed', reason: 'the answer was not complete', tags: [], proposed: [], landmarks: [] },
          { photo: { ...photo, id: 'third' }, state: 'failed', reason: 'constructor', tags: [], proposed: [], landmarks: [] },
          { photo: photos[2], state: 'failed', reason: 'rejected', tags: [], proposed: [], landmarks: [] }]
    }));
    server.on('POST /api/v1/queue/a/retry', entry({ failed: 0 }));
    render(Results, { id: 'a' });
    expect(await screen.findByText('A kite above the beach')).toBeTruthy();
    expect(screen.getByText('Beach')).toBeTruthy();
    await user.click(await screen.findByRole('button', { name: 'Did not work 4' }));
    expect(await screen.findByText('the answer was not complete')).toBeTruthy();
    expect(screen.getByText('constructor')).toBeTruthy(); // Whatever a model says stays as it is.
    expect(screen.getByText('The provider did not accept this picture.')).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Try these again' }));
    await waitFor(() => expect(server.calls('POST /api/v1/queue/a/retry')).toHaveLength(1));
  });
});
