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
