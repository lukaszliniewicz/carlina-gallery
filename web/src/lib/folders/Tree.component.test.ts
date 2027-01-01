import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, onTestFinished } from 'vitest';
import { visit } from '../../test/app-state';
import { fakeServer, status } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { monthOfPhotos, summary } from '../../test/photos';
import { carried } from '../photos/carried.svelte';
import { session } from '../session.svelte';
import { message } from '../ui/message.svelte';
import { folders } from './doing.svelte';
import FolderPage from './FolderPage.svelte';
import Tree from './Tree.svelte';

const library = signedIn().memberships[0].library_id;
const rights = { may_change: true, may_receive: true };
const top = { id: 'a', name: 'Photos', library, kind: 'server', photos: 60, has_folders: true, ...rights };
const phone = { id: 'p', name: 'Phone', library, kind: 'nextcloud', photos: 9, ...rights };
const above = { id: 'a', name: 'Photos' };
const answers = {
  'GET /api/v1/folders': { folders: [top, phone] },
  'GET /api/v1/folders/a': { id: 'a', name: 'Photos', library, path: [], photos: 0, ...rights, folders: [{ id: 'h', name: 'Hel', photos: 50, has_folders: true }, { id: 'k', name: 'Kraków', photos: 10 }] },
  'GET /api/v1/folders/h': { id: 'h', name: 'Hel', library, path: [above], photos: 3, ...rights, folders: [{ id: 'b', name: 'Beach', photos: 47 }] }
};
const row = (name: string) => screen.getByRole('navigation', { name: 'Folders' }).querySelector(`[title="${name}"]`)!.parentElement!;
/** A drag as the browser reports it. */
const drag = (type: string, at: Element) => fireEvent(at, Object.assign(new Event(type, { bubbles: true, cancelable: true }), {
  dataTransfer: { clearData() {}, setData() {}, setDragImage() {} }
}));

describe('folders in the sidebar', () => {
  beforeEach(() => {
    session.signedIn(signedIn());
    message.close();
    folders.here = undefined;
  });

  it('are asked for when somebody opens the one in which they lie', async () => {
    const server = fakeServer(answers);
    const user = userEvent.setup();
    render(Tree);
    await user.click(await screen.findByRole('button', { name: 'Folders in Photos' }));
    expect((await screen.findByRole('link', { name: /^Kraków/ })).getAttribute('href')).toBe('/folders/k');
    expect(screen.queryByRole('button', { name: 'Folders in Kraków' })).toBeNull();
    expect(screen.queryByRole('link', { name: /^Beach/ })).toBeNull();
    expect(server.requests.map(({ path }) => path)).toEqual(['/api/v1/folders', '/api/v1/folders/a']);

    server.on('GET /api/v1/folders/h', status(503));
    await user.click(screen.getByRole('button', { name: 'Folders in Hel' }));
    await waitFor(() => expect(message.text).toBeTruthy());
    expect(screen.getByRole('button', { name: 'Folders in Hel' }).getAttribute('aria-expanded')).toBe('false');
  });

  it('are open around the page of a folder, until somebody closes them', async () => {
    fakeServer({ ...answers, 'GET /api/v1/photos/months': { months: [], undated: { photos: 0, width: 0 } } });
    visit('/folders/h');
    const user = userEvent.setup();
    render(Tree);
    render(FolderPage, { id: 'h' });
    const tree = screen.getByRole('navigation', { name: 'Folders' });
    expect(await within(tree).findByRole('link', { name: /^Beach/ })).toBeTruthy();
    expect((await within(tree).findByRole('link', { name: /^Hel/ })).getAttribute('aria-current')).toBe('page');
    await user.click(within(tree).getByRole('button', { name: 'Folders in Photos' }));
    folders.changes++;
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(within(tree).queryByRole('link', { name: /^Hel/ })).toBeNull();
  });

  it('do not ask for a folder that is gone', async () => {
    const server = fakeServer(answers);
    const user = userEvent.setup();
    render(Tree);
    await user.click(await screen.findByRole('button', { name: 'Folders in Photos' }));
    await user.click(await screen.findByRole('button', { name: 'Folders in Hel' }));
    await screen.findByRole('link', { name: /^Beach/ });
    server.on('GET /api/v1/folders/a', { ...answers['GET /api/v1/folders/a'], folders: [{ id: 'k', name: 'Kraków', photos: 10 }] });
    server.on('GET /api/v1/folders/h', status(404));
    folders.changes++;
    await waitFor(() => expect(screen.queryByRole('link', { name: /^Hel/ })).toBeNull());
    expect(server.calls('GET /api/v1/folders/h')).toHaveLength(1);
  });

  it('open around a folder that has moved while its page is open', async () => {
    const server = fakeServer({ ...answers, 'GET /api/v1/folders/k': { id: 'k', name: 'Kraków', library, path: [above], photos: 10, ...rights, folders: [{ id: 'b', name: 'Beach', photos: 47 }] } });
    const beach = { id: 'b', name: 'Beach', library, photos: 47, ...rights, folders: [] };
    folders.here = { ...beach, path: [above, { id: 'h', name: 'Hel' }] };
    render(Tree);
    await waitFor(() => expect(within(row('Hel').closest('li')!).getByRole('link', { name: /^Beach/ })).toBeTruthy());
    server.on('GET /api/v1/folders/a', { ...answers['GET /api/v1/folders/a'], folders: [{ id: 'h', name: 'Hel', photos: 3 }, { id: 'k', name: 'Kraków', photos: 57, has_folders: true }] });
    folders.changes++;
    folders.here = { ...beach, path: [above, { id: 'k', name: 'Kraków' }] };
    await waitFor(() => expect(within(row('Kraków').closest('li')!).getByRole('link', { name: /^Beach/ })).toBeTruthy());
    // Without a move, a folder that somebody closes stays closed.
    await userEvent.setup().click(screen.getByRole('button', { name: 'Folders in Kraków' }));
    folders.here = { ...folders.here };
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByRole('link', { name: /^Beach/ })).toBeNull();
  });

  it('are up to date when somebody opens them again', async () => {
    const server = fakeServer(answers);
    const user = userEvent.setup();
    render(Tree);
    const [photos, hel] = [await screen.findByRole('button', { name: 'Folders in Photos' }), () => screen.findByRole('button', { name: 'Folders in Hel' })];
    await user.click(photos);
    await user.click(await hel());
    expect((await screen.findByRole('link', { name: /^Beach/ })).textContent).toContain('47');
    await user.click(photos);
    let answer = (_: unknown) => {};
    server.on('GET /api/v1/folders/h', () => new Promise((resolve) => (answer = resolve)));
    await user.click(photos);
    // What was there before shows at once.
    expect(screen.getByRole('link', { name: /^Beach/ }).textContent).toContain('47');
    await waitFor(() => expect(server.calls('GET /api/v1/folders/h')).toHaveLength(2));
    answer({ ...answers['GET /api/v1/folders/h'], folders: [{ id: 'b', name: 'Beach', photos: 46 }] });
    await waitFor(() => expect(screen.getByRole('link', { name: /^Beach/ }).textContent).toContain('46'));

    // Without an answer, it stays.
    await user.click(await hel());
    server.on('GET /api/v1/folders/h', status(503));
    await user.click(await hel());
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.getByRole('link', { name: /^Beach/ })).toBeTruthy();
    expect(message.text).toBeFalsy();
  });

  it('take exactly the photos that somebody began to drag, and leave those chosen that came later', async () => {
    const photos = monthOfPhotos('2026-07', 3);
    let answer = (_: unknown) => {};
    const server = fakeServer({
      ...answers, 'GET /api/v1/photos/months': { months: [summary('2026-07', photos)], undated: { photos: 0, width: 0 } }, 'GET /api/v1/photos': { photos, next: null },
      'POST /api/v1/photos/changes': () => new Promise((resolve) => (answer = resolve)), 'POST /api/v1/previews/requests': status(204),
      ...Object.fromEntries(photos.map(({ id }) => [`GET /api/v1/photos/${encodeURIComponent(id)}`, { may: { like: false } }]))
    });
    visit('/folders/h');
    render(Tree);
    render(FolderPage, { id: 'h' });
    onTestFinished(() => void window.dispatchEvent(new Event('dragend')));
    const user = userEvent.setup();
    const ticks = await waitFor(() => {
      const found = [...document.querySelectorAll<HTMLElement>('.tile .tick')];
      expect(found).toHaveLength(3);
      return found;
    });
    await screen.findByRole('link', { name: /^Kraków/ });
    const tiles = [...document.querySelectorAll<HTMLElement>('[data-photo]')];
    const ids = tiles.map((tile) => tile.dataset.photo);
    await user.click(ticks[0]);
    await drag('dragstart', tiles[0]);
    expect(carried.count).toBe(1);
    // For example a stretch that was still loading
    await fireEvent.click(ticks[1]);
    await drag('drop', row('Kraków'));
    await waitFor(() => expect(server.calls('POST /api/v1/photos/changes')).toHaveLength(1));
    expect(server.calls('POST /api/v1/photos/changes')[0].body).toMatchObject({ photos: [ids[0]] });
    answer({ id: 'c', changed: 1, refused: [], refused_total: 0 });
    await waitFor(() => expect(message.text).toBe('1 photo moved to “Kraków”'));
    expect(await screen.findByText('1 photo chosen')).toBeTruthy();
  });

  it('take the photos that somebody drags there', async () => {
    const photos = monthOfPhotos('2026-07', 3);
    const server = fakeServer({
      ...answers, 'GET /api/v1/photos/months': { months: [summary('2026-07', photos)], undated: { photos: 0, width: 0 } }, 'GET /api/v1/photos': { photos, next: null },
      'POST /api/v1/photos/changes': ({ body }: { body: unknown }) => ({ id: 'c', changed: (body as { photos: string[] }).photos.length, refused: [], refused_total: 0 })
    });
    visit('/folders/h');
    render(Tree);
    render(FolderPage, { id: 'h' });
    onTestFinished(() => void window.dispatchEvent(new Event('dragend')));
    const tiles = await waitFor(() => {
      const found = [...document.querySelectorAll<HTMLElement>('[data-photo]')];
      expect(found).toHaveLength(3);
      return found;
    });
    await screen.findByRole('link', { name: /^Kraków/ });

    await drag('dragstart', tiles[1]);
    expect(carried.count).toBe(1);
    expect(screen.getByText(/^Let go above a folder\./)).toBeTruthy();
    // Neither the folder in which they are already nor one of another source takes them.
    for (const name of ['Hel', 'Phone']) {
      await drag('dragenter', row(name));
      expect(row(name).className).toMatch(/\bout\b/);
      // The browser only lets go where somebody has prevented this event.
      expect(await drag('dragover', row(name))).toBe(true);
    }

    await drag('dragenter', row('Kraków'));
    expect(row('Kraków').className).toMatch(/\bover\b/);
    expect(await drag('dragover', row('Kraków'))).toBe(false);
    await drag('drop', row('Kraków'));
    await waitFor(() => expect(message.text).toBe('1 photo moved to “Kraków”'));
    expect(server.calls('POST /api/v1/photos/changes')[0].body).toMatchObject({ photos: [tiles[1].dataset.photo], change: { move: { to: 'k', number: true } } });
    expect(carried.count).toBe(0);
    // The numbers beside the folders are new as well.
    await waitFor(() => expect(server.calls('GET /api/v1/folders').length).toBeGreaterThan(1));
  });
});
