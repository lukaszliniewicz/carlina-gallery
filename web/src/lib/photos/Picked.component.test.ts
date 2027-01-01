import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, status, type RecordedRequest } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { monthOfPhotos, summary } from '../../test/photos';
import { session } from '../session.svelte';
import type { Question } from './api';
import { Chosen } from './chosen.svelte';
import { PhotoList } from './list.svelte';
import Picked from './Picked.svelte';

const goto = vi.hoisted(() => vi.fn());
vi.mock('$app/navigation', async (original) => ({ ...(await original()), goto }));

const changes = 'POST /api/v1/photos/changes';
const photos = monthOfPhotos('2024-07', 4);

let server: ReturnType<typeof fakeServer>;
let list: PhotoList;
const madeAlbum = ({ body }: RecordedRequest) => ({ id: 'new', photos: 0, cover: [], may: { change: true, hide: false }, ...(body as object) });

/** What the server remembers of all four */
let favourite: boolean;

beforeEach(() => {
  favourite = true;
  session.signedIn(signedIn());
  HTMLDialogElement.prototype.showModal = function () { this.open = true; };
  server = fakeServer({
    'GET /api/v1/photos/months': { months: [summary('2024-07', photos)], undated: { photos: 0, width: 0 } },
    'GET /api/v1/photos': () => ({ photos: photos.map((photo) => ({ ...photo, favourite })), next: null }),
    // The gallery finds photos that are like the first one.
    ...Object.fromEntries(photos.map(({ id }, index) => [`GET /api/v1/photos/${encodeURIComponent(id)}`, { may: { like: index === 0 } }])),
    [changes]: ({ body }: RecordedRequest) => {
      ({ favourite = favourite } = (body as { change: { favourite?: boolean } }).change);
      return { changed: 1, unchanged: 0, refused: [], refused_total: 0, pending: false };
    }
  });
  return () => list.close();
});

async function show(question: Question = {}) {
  list = new PhotoList(question);
  await list.refresh();
  list.want(list.blocks);
  await waitFor(() => expect(list.present).toHaveLength(4));
  const chosen = new Chosen(list);
  render(Picked, { list, chosen, title: 'Photos', placing: false, onend: () => {} });
  return { chosen, user: userEvent.setup() };
}

const last = () => (server.calls(changes).at(-1) as RecordedRequest).body;

describe('chosen photos', () => {
  it('stay chosen for the next thing, until they are gone', async () => {
    const { chosen, user } = await show();
    chosen.mark(photos.slice(0, 2), true);
    await user.click(await screen.findByRole('button', { name: 'Take out of the favourites' }));
    await waitFor(() => expect(last()).toMatchObject({ change: { favourite: false } }));
    await user.click(await screen.findByRole('button', { name: 'Favourite' }));
    await waitFor(() => expect(last()).toMatchObject({ change: { favourite: true } }));
    expect(chosen.count).toBe(2);
    await user.click(screen.getByRole('button', { name: 'Move to the trash' }));
    await waitFor(() => expect(chosen.count).toBe(0));
  });

  it('make a new album', async () => {
    const { chosen, user } = await show();
    server.on('GET /api/v1/albums', { albums: [] });
    server.on('POST /api/v1/albums', madeAlbum);
    chosen.mark(photos.slice(0, 2), true);
    await user.click(await screen.findByRole('button', { name: 'Add to an album' }));
    await user.type(await screen.findByRole('textbox'), 'Hel');
    await user.click(await screen.findByRole('button', { name: 'Create “Hel”', hidden: true }));
    await waitFor(() => expect(last()).toEqual({ photos: photos.slice(0, 2).map(({ id }) => id), change: { add_to_album: 'new' } }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('go into the album that was made before when the first try has failed', async () => {
    const { chosen, user } = await show();
    server.on('GET /api/v1/albums', { albums: [] });
    server.on('POST /api/v1/albums', madeAlbum);
    chosen.mark(photos.slice(0, 2), true);
    server.on('POST /api/v1/photos/changes', status(500));
    await user.click(await screen.findByRole('button', { name: 'Add to an album' }));
    await user.type(await screen.findByRole('textbox'), 'Hel');
    await user.click(await screen.findByRole('button', { name: 'Create “Hel”', hidden: true }));
    const made = await screen.findByRole('button', { name: /^Hel/, hidden: true });
    expect(screen.queryByRole('button', { name: 'Create “Hel”', hidden: true })).toBeNull();
    server.on('POST /api/v1/photos/changes', { changed: 2, unchanged: 0, refused: [], refused_total: 0, pending: false });
    await user.click(made);
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(server.calls('POST /api/v1/albums')).toHaveLength(1);
  });

  it('lead to photos that are like one of them', async () => {
    const { chosen, user } = await show();
    const similar = () => screen.queryByRole('button', { name: 'Similar photos', hidden: true });
    chosen.mark([photos[1]], true);
    await waitFor(() => expect(server.calls(`GET /api/v1/photos/${encodeURIComponent(photos[1].id)}`)).toHaveLength(1));
    expect(similar()).toBeNull();
    chosen.mark([photos[1]], false);
    chosen.mark([photos[0]], true);
    await waitFor(() => expect(similar()).toBeTruthy());
    chosen.mark([photos[1]], true);
    await waitFor(() => expect(similar()).toBeNull());
    chosen.mark([photos[1]], false);
    await waitFor(() => expect(similar()).toBeTruthy());
    await user.click(similar()!);
    expect(goto).toHaveBeenLastCalledWith(`/?${new URLSearchParams({ like: photos[0].id })}`);
  });

  it('get a tag whose name differs from another one only by an accent', async () => {
    const { chosen, user } = await show();
    server.on('POST /api/v1/photos/summary', { photos: 1, bytes: 1, tags: [], albums: [] });
    server.on('GET /api/v1/photos/suggestions', { suggestions: [{ kind: 'tag', label: 'Café', condition: { tag: 'c' } }] });
    chosen.mark([photos[0]], true);
    await user.click(await screen.findByRole('button', { name: 'Add or remove tags' }));
    await user.type(await screen.findByRole('textbox'), 'cafe');
    expect(await screen.findByRole('button', { name: 'Café', hidden: true })).toBeTruthy();
    await user.keyboard('{Enter}');
    await user.keyboard('{Enter}{Enter}');
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(server.calls('POST /api/v1/photos/changes').map(({ body }) => body)).toEqual([{ photos: [photos[0].id], change: { add_tags: ['cafe'] } }]);
  });

  it('are not chosen any more when they do not belong to the page', async () => {
    const { chosen, user } = await show({ selection: { tag: 'c' } });
    server.on('POST /api/v1/photos/summary', { photos: 2, bytes: 1, tags: [{ id: 'c', name: 'Café', photos: 2 }], albums: [] });
    server.on('POST /api/v1/photos/within', { photos: [photos[1].id] });
    server.on('GET /api/v1/photos/suggestions', { suggestions: [] });
    chosen.mark(photos.slice(0, 2), true);
    await user.click(await screen.findByRole('button', { name: 'Add or remove tags' }));
    await user.click(await screen.findByRole('button', { name: /Café/, hidden: true }));
    // The first of them has lost its tag, and the other one has it from somebody else.
    server.on('GET /api/v1/photos', { photos: photos.slice(1), next: null });
    server.on('GET /api/v1/photos/months', { months: [summary('2024-07', photos.slice(1))], undated: { photos: 0, width: 0 } });
    await user.click(screen.getByRole('button', { name: 'Save', hidden: true }));
    await waitFor(() => expect(chosen.which()).toEqual({ photos: [photos[1].id] }));
    expect(server.calls('POST /api/v1/photos/within').at(-1)!.body).toEqual({ selection: { tag: 'c' }, photos: photos.slice(0, 2).map(({ id }) => id) });
  });

  it('do not close the next dialog when a change ends whose dialog is closed already', async () => {
    const { chosen, user } = await show();
    let answer = (_: object) => {};
    server.on('POST /api/v1/photos/changes', () => new Promise((resolve) => (answer = resolve)));
    server.on('GET /api/v1/albums', { albums: [] });
    chosen.mark(photos.slice(0, 2), true);
    await user.click(await screen.findByRole('button', { name: 'Change the date' }));
    await user.click(await screen.findByRole('button', { name: 'Save', hidden: true }));
    await user.click(screen.getByRole('button', { name: 'Cancel', hidden: true }));
    await user.click(await screen.findByRole('button', { name: 'Add to an album' }));
    answer({ changed: 2, unchanged: 0, refused: [], refused_total: 0, pending: false });
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.getByRole('dialog', { hidden: true })).toBeTruthy();
  });

  it('can get a person whose face cannot be seen', async () => {
    session.config = { ...session.config!, people: true };
    server.on('GET /api/v1/people', { people: [], groups: [], small: 0, hidden: 0, doubts: [] });
    server.on('POST /api/v1/people/photos', { undo: 'u' });
    const { chosen, user } = await show();
    chosen.mark(photos.slice(0, 2), true);
    await user.click(await screen.findByRole('button', { name: 'Add a person', hidden: true }));
    await user.type(await screen.findByLabelText('Name'), 'Ewa{Enter}');
    await waitFor(() => expect(server.calls('POST /api/v1/people/photos')[0]?.body).toEqual({ photos: photos.slice(0, 2).map(({ id }) => id), name: 'Ewa' }));
    await waitFor(() => expect(screen.queryByLabelText('Name')).toBeNull());
    expect(chosen.count).toBe(2);
    chosen.all();
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Add a person', hidden: true })).toBeNull());
  });

  it('do not stay chosen unseen when the window for a person was closed before the answer', async () => {
    session.config = { ...session.config!, people: true };
    let answer = (_: object) => {};
    server.on('GET /api/v1/people', { people: [], groups: [], small: 0, hidden: 0, doubts: [] });
    server.on('POST /api/v1/people/photos', () => new Promise((resolve) => (answer = resolve)));
    server.on('POST /api/v1/photos/within', { photos: [photos[1].id] });
    const { chosen, user } = await show({ selection: { not: { person: 'ewa' } } });
    chosen.mark(photos.slice(0, 2), true);
    await user.click(await screen.findByRole('button', { name: 'Add a person', hidden: true }));
    await user.type(await screen.findByLabelText('Name'), 'Ewa{Enter}');
    await fireEvent(screen.getByRole('dialog', { hidden: true }), new Event('close'));
    expect(screen.queryByLabelText('Name')).toBeNull();
    answer({ undo: 'u' });
    await waitFor(() => expect(chosen.which()).toEqual({ photos: [photos[1].id] }));
  });

  it('lose their hearts also when all are chosen', async () => {
    const { chosen, user } = await show({ selection: { favourite: 'mine' } });
    chosen.all();
    await user.click(await screen.findByRole('button', { name: 'Take out of the favourites' }));
    await waitFor(() => expect(last()).toEqual({ selection: { favourite: 'mine' }, expected: 4, change: { favourite: false } }));
    await waitFor(() => expect(chosen.count).toBe(0));
  });
});
