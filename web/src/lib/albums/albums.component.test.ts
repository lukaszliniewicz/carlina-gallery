import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { fakeServer, status, type RecordedRequest } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { monthOfPhotos, summary } from '../../test/photos';
import { session } from '../session.svelte';
import { refreshLists } from '../photos/list.svelte';
import Photos from '../photos/Photos.svelte';
import AlbumPage from './AlbumPage.svelte';
import Albums from './Albums.svelte';
import type { Album } from './api';
import Collect from './Collect.svelte';

const [june, july] = [monthOfPhotos('2024-06', 3, 1), monthOfPhotos('2024-07', 3, 1)];
const album = (more: Partial<Album> = {}): Album => ({
  id: 'a', name: 'Hel', library: 'photos', private: true, smart: false, order: 'date', created: '2024-08-01T10:00:00Z', photos: 6, from: '2024-06-26', until: '2024-07-28',
  cover: [], may: { change: true, hide: true }, ...more
});
const ids = () => [...document.querySelectorAll<HTMLElement>('[data-photo]')].map(({ dataset }) => dataset.photo);

let server: ReturnType<typeof fakeServer>;

beforeEach(() => {
  session.signedIn(signedIn());
  // The test environment does not know how to show dialogs and menus.
  HTMLDialogElement.prototype.showModal = function () { this.open = true; };
  Object.defineProperty(HTMLElement.prototype, 'clientWidth', { configurable: true, get: () => 1100 });
  server = fakeServer({
    'GET /api/v1/albums/a': album(),
    'GET /api/v1/photos/months': { months: [summary('2024-07', july), summary('2024-06', june)], undated: { photos: 0, width: 0 } },
    'GET /api/v1/photos': ({ query }: RecordedRequest) => {
      if (query.get('sort') === 'album') return { photos: [july[0], june[0], july[1], june[1], july[2], june[2]], next: null };
      return { photos: query.get('month') === '2024-07' ? july : june, next: null };
    },
    'POST /api/v1/previews/requests': { photos: [] }
  });
  return () => delete (HTMLElement.prototype as { clientWidth?: number }).clientWidth;
});

describe('albums', () => {
  it('are shown with what they hold and who sees them', async () => {
    server.on('GET /api/v1/albums', { albums: [album(), album({ id: 'b', name: 'All of the sea', private: false, smart: true, photos: 1, from: undefined })] });
    render(Albums);
    const one = await screen.findByRole('link', { name: /Hel/ });
    expect(one.getAttribute('href')).toBe('/albums/a');
    expect(one.textContent!.replace(/\s+/g, ' ')).toMatch(/6 photos, 26 June – 28 July 2024 Only you/);
    expect(screen.getByRole('link', { name: /All of the sea/ }).textContent!.replace(/\s+/g, ' ')).toMatch(/1 photo Fills itself/);
  });

  it('can be sorted, and the page remembers how', async () => {
    const user = userEvent.setup();
    const some = ['Hel 10', 'Åland', 'Hel 9', 'Zoo', 'Alps', 'Sopot'].map((name, index) => album({ id: String(index), name, created: `2024-08-0${9 - index}T10:00:00Z` }));
    server.on('GET /api/v1/albums', { albums: [...some].reverse() });
    const names = () => screen.getAllByRole('listitem').map((item) => item.querySelector('b')!.textContent);
    const page = render(Albums);
    await user.selectOptions(await screen.findByRole('combobox', { name: 'Order of the albums' }), 'By name');
    expect(names()).toEqual(['Åland', 'Alps', 'Hel 9', 'Hel 10', 'Sopot', 'Zoo']);
    page.unmount();
    render(Albums);
    await waitFor(() => expect(names()[0]).toBe('Åland'));
    await user.selectOptions(screen.getByRole('combobox', { name: 'Order of the albums' }), 'Newest album first');
    expect(names()[0]).toBe('Hel 10');
    localStorage.clear();
  });

  it('can be put into the usual order again when there are only a few left', async () => {
    localStorage.setItem('order-of-albums', 'created');
    // The server leaves out zeros at the end of a second.
    server.on('GET /api/v1/albums', { albums: [album({ id: '1', name: 'Older', created: '2024-08-01T10:00:00.1Z' }), album({ id: '2', name: 'Newer', created: '2024-08-01T10:00:00.11Z' })] });
    render(Albums);
    const names = () => screen.getAllByRole('listitem').map((item) => item.querySelector('b')!.textContent);
    const order = await screen.findByRole('combobox', { name: 'Order of the albums' });
    expect(names()).toEqual(['Newer', 'Older']);
    await userEvent.setup().selectOptions(order, 'Newest photo first');
    expect(names()).toEqual(['Older', 'Newer']);
    expect(screen.queryByRole('combobox', { name: 'Order of the albums' })).toBeNull();
    localStorage.clear();
  });

  it('say how many photos there are now, after one has been taken out', async () => {
    const page = render(AlbumPage, { id: 'a' });
    await screen.findByText(/^6 photos, 26 June – 28 July 2024/);
    await waitFor(() => expect(ids()).toHaveLength(6));
    expect(server.calls('GET /api/v1/albums/a')).toHaveLength(1);
    server.on('GET /api/v1/albums/a', album({ photos: 3, until: '2024-06-28' }));
    server.on('GET /api/v1/photos/months', { months: [summary('2024-06', june)], undated: { photos: 0, width: 0 } });
    await refreshLists();
    await screen.findByText(/^3 photos, 26 – 28 June 2024/);
    page.unmount();
  });

  describe('while photos come or go', () => {
    const fewer = album({ photos: 3, until: '2024-06-28' });

    async function open() {
      render(AlbumPage, { id: 'a' });
      await screen.findByText(/^6 photos/);
      await waitFor(() => expect(ids()).toHaveLength(6));
      server.on('GET /api/v1/photos/months', { months: [summary('2024-06', june)], undated: { photos: 0, width: 0 } });
    }

    it('ask again for their number if there was no answer', async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
      onTestFinished(() => void vi.useRealTimers());
      await open();
      server.on('GET /api/v1/albums/a', status(503));
      await refreshLists();
      await waitFor(() => expect(server.calls('GET /api/v1/albums/a')).toHaveLength(2));
      server.on('GET /api/v1/albums/a', fewer);
      await vi.advanceTimersByTimeAsync(5100);
      expect(await screen.findByText(/^3 photos, 26 – 28 June 2024/)).toBeTruthy();
    });

    it('keep what somebody is writing about them', async () => {
      const user = userEvent.setup();
      await open();
      await user.click(screen.getByRole('button', { name: 'Edit the album' }));
      await user.type(screen.getByRole('textbox', { name: 'Name' }), ' and Sopot');
      server.on('GET /api/v1/albums/a', fewer);
      await refreshLists();
      await screen.findByText(/^3 photos/);
      expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Name' }).value).toBe('Hel and Sopot');
    });

    it('do not get their old name back from a late answer', async () => {
      const user = userEvent.setup();
      let answer = (_: Album) => {};
      await open();
      server.on('GET /api/v1/albums/a', () => new Promise((resolve) => (answer = resolve)));
      await refreshLists();
      await waitFor(() => expect(server.calls('GET /api/v1/albums/a')).toHaveLength(2));
      server.on('PATCH /api/v1/albums/a', ({ body }: RecordedRequest) => ({ ...fewer, ...(body as Partial<Album>) }));
      await user.click(screen.getByRole('button', { name: 'Edit the album' }));
      await user.type(screen.getByRole('textbox', { name: 'Name' }), ' and Sopot');
      await user.click(screen.getByRole('button', { name: 'Save' }));
      expect(await screen.findByRole('heading', { name: 'Hel and Sopot' })).toBeTruthy();
      answer(fewer);
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(screen.getByRole('heading', { name: 'Hel and Sopot' })).toBeTruthy();
    });
  });

  it('say who sees them, and what they fill themselves with', async () => {
    server.on('GET /api/v1/albums/a', album({ library: signedIn().memberships[0].library_id, private: false, smart: true, photos: 1, from: undefined, until: undefined, fills: [
      { condition: { place: 7 }, label: 'Sopot' }, { condition: { taken: '2024-summer' }, label: 'Summer 2024' }, { condition: { taken: '2023-07' }, label: 'July 2023', or: true },
      { condition: { not: { located: true } } }, { condition: { not: { has: 'people' } } }, { condition: { has: 'text' } }, { condition: { not: { favourite: 'mine' } } }, { condition: { name: 'IMG' } }, { condition: { tag: 'x' }, missing: true }
    ] }));
    render(AlbumPage, { id: 'a' });
    const about = await screen.findByText(/^1 photo\. Everyone in/);
    expect(about.textContent!.replace(/\s+/g, ' ')).toMatch(/It fills itself with: Sopot, Summer 2024 or July 2023, Without a place, No face found, Text read in it, Not a favourite, “IMG” in the file name, No longer there\./);
  });

  it('begin with the oldest photo', async () => {
    render(AlbumPage, { id: 'a' });
    await waitFor(() => expect(ids()).toEqual([...june.toReversed(), ...july.toReversed()].map(({ id }) => id)));
    expect(document.querySelector('[data-photo]')!.getAttribute('href')).toBe(`/photo/${june[2].id}?album=a`);
  });

  it('can be put in order by hand', async () => {
    const user = userEvent.setup();
    render(AlbumPage, { id: 'a' });
    server.on('PATCH /api/v1/albums/a', ({ body }: RecordedRequest) => album(body as Partial<Album>));
    await user.click(await screen.findByRole('button', { name: 'Edit the album' }));
    await user.click(screen.getByRole('radio', { name: /^By hand/ }));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(ids()).toEqual([july[0], june[0], july[1], june[1], july[2], june[2]].map(({ id }) => id)));
    expect(screen.queryAllByRole('heading', { level: 2 })).toHaveLength(0);

    // Chosen in any order, they keep the one that they have.
    server.on('POST /api/v1/albums/a/order', status(204));
    for (const { id } of [june[2], july[1]]) document.querySelector<HTMLElement>(`.tile:has([data-photo="${id}"]) .tick`)!.click();
    await user.click(await screen.findByRole('button', { name: 'Move within the album', hidden: true }));
    document.querySelector<HTMLElement>(`[data-photo="${june[0].id}"]`)!.click();
    await waitFor(() => expect(server.calls('POST /api/v1/albums/a/order').map(({ body }) => body))
      .toEqual([{ photos: [july[1].id, june[2].id], before: june[0].id }]));
  });

  describe('that are new', () => {
    beforeEach(() => {
      session.signedIn({ ...signedIn(), memberships: ['other', 'photos'].map((id) => ({ ...signedIn().memberships[0], library_id: id, library_name: id })) });
    });
    const library = () => screen.getByRole<HTMLSelectElement>('combobox', { name: 'Library' }).value;

    it('begin in the library in which there are albums with photos', async () => {
      const user = userEvent.setup();
      server.on('GET /api/v1/albums', { albums: [album({ photos: 0, library: 'other' }), album({ id: 'b' })] });
      render(Albums);
      await screen.findAllByRole('link', { name: /Hel/ });
      await user.click(screen.getByRole('button', { name: 'New album' }));
      expect(library()).toBe('photos');
    });

    it('stay in the library that somebody has chosen, also when the albums come later', async () => {
      const user = userEvent.setup();
      let answer = (_: object) => {};
      server.on('GET /api/v1/albums', () => new Promise((resolve) => (answer = resolve)));
      server.on('POST /api/v1/albums', album({ id: 'new' }));
      render(Albums);
      await user.click(screen.getByRole('button', { name: 'New album' }));
      await user.selectOptions(screen.getByRole('combobox', { name: 'Library' }), 'photos');
      answer({ albums: [album({ library: 'other' })] });
      await waitFor(() => expect(document.querySelector('a[href="/albums/a"]')).toBeTruthy());
      expect(library()).toBe('photos');
      await user.type(screen.getByRole('textbox', { name: 'Name' }), 'Sea');
      await user.click(screen.getByRole('button', { name: 'Create “Sea”' }));
      await waitFor(() => expect(server.calls('POST /api/v1/albums')[0]?.body).toMatchObject({ library: 'photos' }));
    });

    it('begin in the library of the photos on the page', async () => {
      const user = userEvent.setup();
      server.on('GET /api/v1/photos/labels', { labels: [] });
      render(Photos, { question: { selection: { place: 7 } }, within: '?place=7', search: true });
      await waitFor(() => expect(ids().length).toBeGreaterThan(0));
      await user.click(screen.getByRole('button', { name: 'Keep as an album' }));
      expect(library()).toBe('photos');
    });

    it('are not shared in a library in which this person only looks', async () => {
      const user = userEvent.setup();
      const [{ ...first }] = signedIn().memberships;
      session.signedIn({ ...signedIn(), memberships: [{ ...first, library_id: 'photos', library_name: 'Photos', role: 'owner' }, { ...first, library_id: 'other', library_name: 'Other', role: 'viewer' }] });
      server.on('GET /api/v1/albums', { albums: [] });
      server.on('POST /api/v1/albums', () => new Promise(() => {}));
      render(Albums);
      await user.click(screen.getByRole('button', { name: 'New album' }));
      await user.click(screen.getByRole('checkbox', { name: 'Everyone in Photos can see it' }));
      await user.selectOptions(screen.getByRole('combobox', { name: 'Library' }), 'other');
      await user.type(screen.getByRole('textbox', { name: 'Name' }), 'Sea');
      await user.click(screen.getByRole('button', { name: 'Create “Sea”' }));
      expect(server.calls('POST /api/v1/albums')[0].body).toEqual({ name: 'Sea', private: true, library: 'other' });
    });
  });

  it('do not change the page after their settings were closed', async () => {
    const user = userEvent.setup();
    let answer = (_: Album) => {};
    server.on('PATCH /api/v1/albums/a', () => new Promise((resolve) => (answer = resolve)));
    render(AlbumPage, { id: 'a' });
    await user.click(await screen.findByRole('button', { name: 'Edit the album' }));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await user.click(screen.getByRole('button', { name: 'Cancel' }));
    await user.click(screen.getByRole('button', { name: 'Edit the album' }));
    answer(album());
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.getByRole('button', { name: 'Save' })).toBeTruthy();
  });

  it('wait for a connection when somebody chooses photos for them', async () => {
    server.on('GET /api/v1/albums/a', status(503));
    vi.useFakeTimers({ shouldAdvanceTime: true });
    render(Collect, { id: 'a', within: '' });
    expect((await screen.findByRole('alert')).textContent).toContain('tries again by itself');
    server.on('GET /api/v1/albums/a', album());
    await vi.advanceTimersByTimeAsync(5100);
    expect(await screen.findByRole('heading', { name: /Hel/ })).toBeTruthy();
    vi.useRealTimers();
  });

  it('are taken back only by the person who made them', async () => {
    const user = userEvent.setup();
    server.on('GET /api/v1/albums/a', album({ private: false, may: { change: true, hide: false } }));
    server.on('PATCH /api/v1/albums/a', ({ body }: RecordedRequest) => album(body as Partial<Album>));
    render(AlbumPage, { id: 'a' });
    await user.click(await screen.findByRole('button', { name: 'Edit the album' }));
    expect(screen.queryByRole('checkbox')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Save' }));
    // The server would refuse everything if this said who sees it.
    await waitFor(() => expect(server.calls('PATCH /api/v1/albums/a')[0].body).toEqual({ name: 'Hel', description: '', order: 'date' }));
  });

  it('say why they cannot be taken back while another album needs them', async () => {
    const user = userEvent.setup();
    session.signedIn({ ...signedIn(), memberships: [{ ...signedIn().memberships[0], library_id: 'photos', library_name: 'Photos', role: 'owner' }] });
    server.on('GET /api/v1/albums/a', album({ private: false }));
    server.on('PATCH /api/v1/albums/a', status(409, { error: { code: 'album_needed', message: 'needed' } }));
    render(AlbumPage, { id: 'a' });
    await user.click(await screen.findByRole('button', { name: 'Edit the album' }));
    await user.click(screen.getByRole('checkbox', { name: 'Everyone in Photos can see it' }));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('alert')).textContent).toMatch(/An album that everyone sees takes its photos from this one/);
  });

  it('are deleted only when somebody says so twice', async () => {
    const user = userEvent.setup();
    render(AlbumPage, { id: 'a' });
    await user.click(await screen.findByRole('button', { name: 'Edit the album' }));
    await user.click(screen.getByRole('button', { name: 'Delete the album' }));
    expect(server.calls('DELETE /api/v1/albums/a')).toHaveLength(0);
    server.on('DELETE /api/v1/albums/a', status(204));
    await user.click(screen.getByRole('button', { name: 'Delete it now' }));
    await vi.waitFor(() => expect(server.calls('DELETE /api/v1/albums/a')).toHaveLength(1));
  });

  it('by meaning say when the model does not answer', async () => {
    server.on('GET /api/v1/albums', { albums: [album({ smart: true, photos: 0, from: undefined, unavailable: true })] });
    render(Albums);
    expect((await screen.findByRole('link', { name: /Hel/ })).textContent).toContain('Its photos cannot be found right now');
  });

  it('are not called gone when they could not be loaded, and appear later by themselves', async () => {
    server.on('GET /api/v1/albums/a', status(503));
    vi.useFakeTimers({ shouldAdvanceTime: true });
    render(AlbumPage, { id: 'a' });
    expect((await screen.findByRole('alert')).textContent).toContain('tries again by itself');
    expect(screen.queryByText('This album is not here')).toBeNull();
    server.on('GET /api/v1/albums/a', album());
    await vi.advanceTimersByTimeAsync(5100);
    await waitFor(() => expect(ids()).toHaveLength(6));
    vi.useRealTimers();
  });

  it('that are gone say so', async () => {
    server.on('GET /api/v1/albums/a', status(404));
    render(AlbumPage, { id: 'a' });
    expect(await screen.findByRole('heading', { name: 'This album is not here' })).toBeTruthy();
  });
});
