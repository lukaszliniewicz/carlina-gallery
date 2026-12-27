import { render, screen } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { monthOfPhotos, summary } from '../../test/photos';
import { questionIn } from '../photos/question';
import { session } from '../session.svelte';
import FolderPage from './FolderPage.svelte';
import Folders from './Folders.svelte';

const goto = vi.hoisted(() => vi.fn());
vi.mock('$app/navigation', async (original) => ({ ...(await original()), goto }));

const source = { id: 'a', name: 'Photos', library: signedIn().memberships[0].library_id, kind: 'nextcloud', photos: 1200 };

describe('folders', () => {
  beforeEach(() => {
    goto.mockReset();
    session.signedIn(signedIn());
  });

  it('say whose they are when several have the same name', async () => {
    fakeServer({ 'GET /api/v1/folders': { folders: [source, { ...source, id: 'b', kind: 'server' }] } });
    render(Folders);
    const [first, second] = await screen.findAllByRole('link', { name: /Photos/ });
    expect(first.getAttribute('href')).toBe('/folders/a');
    expect(first.textContent).toContain(`${signedIn().memberships[0].library_name}, in Nextcloud`);
    expect(second.textContent).toContain('on the server');
  });

  it('can be connected when there are none, by those who may', async () => {
    session.config = { ...session.config!, source_management_enabled: true };
    fakeServer({ 'GET /api/v1/folders': { folders: [] } });
    const page = render(Folders);
    expect((await screen.findByRole('link', { name: 'Add a folder with photos' })).getAttribute('href')).toBe('/settings/folders');
    page.unmount();
    session.signedIn(signedIn({ memberships: [{ ...signedIn().memberships[0], role: 'viewer' }] }));
    render(Folders);
    expect(await screen.findByRole('heading', { name: 'No folder is connected' })).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Add a folder with photos' })).toBeNull();
  });

  it('open by themselves when there is only one', async () => {
    fakeServer({ 'GET /api/v1/folders': { folders: [source] } });
    render(Folders);
    await vi.waitFor(() => expect(goto).toHaveBeenCalledWith('/folders/a', { replace: true }));
  });

  it('show what is in them, and ask for photos only where there are some', async () => {
    const server = fakeServer({
      'GET /api/v1/folders/c': { id: 'c', name: '2024', path: [{ id: 'a', name: 'Photos' }], folders: [{ id: 'd', name: 'Hel', photos: 1200 }], photos: 0 }
    });
    render(FolderPage, { id: 'c' });
    expect((await screen.findByRole('link', { name: /^Hel/ })).getAttribute('href')).toBe('/folders/d');
    expect(screen.getByRole('link', { name: 'Back to Photos' }).getAttribute('href')).toBe('/folders/a');
    expect(screen.getByRole('link', { name: 'All in this folder and below it: 1,200 photos' }).getAttribute('href')).toBe('/?folder=c');
    expect(server.requests.some(({ path }) => path.includes('/photos'))).toBe(false);
  });

  it('list only their own photos', async () => {
    const photos = monthOfPhotos('2026-07', 3);
    const server = fakeServer({
      'GET /api/v1/uploads/destinations': { destinations: [{ library: 'l', folder: 'a', name: 'Photos' }], limits: { max_bytes: 1, max_concurrency: 1 } },
      'GET /api/v1/folders/d': { id: 'd', name: 'Hel', path: [{ id: 'a', name: 'Photos' }, { id: 'c', name: '2024' }], folders: [], photos: 3 },
      'GET /api/v1/photos/months': { months: [summary('2026-07', photos)], undated: { photos: 0, width: 0 } },
      'GET /api/v1/photos': { photos, next: null }
    });
    render(FolderPage, { id: 'd' });
    expect((await screen.findByRole('navigation', { name: 'Folders above' })).textContent!.replace(/\s+/g, ' ').trim()).toBe('Photos/2024/Hel');
    await vi.waitFor(() => expect(server.calls('GET /api/v1/photos/months')[0]?.query.get('selection')).toBe('{"folder":"d"}'));
    expect(questionIn('?folder=d')).toEqual({ selection: { folder: 'd', subfolders: true } });
  });

  it('that are gone say so', async () => {
    fakeServer({ 'GET /api/v1/folders/x': status(404) });
    render(FolderPage, { id: 'x' });
    expect(await screen.findByRole('heading', { name: 'This folder is not here' })).toBeTruthy();
  });
});
