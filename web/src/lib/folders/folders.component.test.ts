import { render, screen, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { monthOfPhotos, summary } from '../../test/photos';
import { questionIn } from '../photos/question';
import { session } from '../session.svelte';
import { message } from '../ui/message.svelte';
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

  it('appear by themselves when the connection is back', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const server = fakeServer({ 'GET /api/v1/folders': status(503) });
    render(Folders);
    expect((await screen.findByRole('alert')).textContent).toContain('tries again by itself');
    server.on('GET /api/v1/folders', { folders: [source, { ...source, id: 'b' }] });
    await vi.advanceTimersByTimeAsync(5100);
    expect(await screen.findAllByRole('link', { name: /Photos/ })).toHaveLength(2);
    expect(screen.queryByRole('alert')).toBeNull();
    vi.useRealTimers();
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

  it('can be left out, with a way back, by those who may', async () => {
    session.config = { ...session.config!, source_management_enabled: true };
    const inside = { id: 'd', name: 'Hel', path: [{ id: 'a', name: 'Photos' }, { id: 'c', name: '2024' }], folders: [{ id: 'e', name: 'Beach', photos: 3 }], photos: 0 };
    const rules = [{ action: 'exclude', matcher: 'prefix', pattern: '/Work' }];
    const state = { active_policy: { id: 'old', name: 'Folders', default_action: 'include', case_mode: 'sensitive', rules }, policies: [] };
    const server = fakeServer({
      'GET /api/v1/folders/d': { ...inside, source: 's' },
      'GET /api/v1/folders/a': { id: 'a', name: 'Photos', path: [], folders: [{ id: 'c', name: '2024', photos: 3 }, { id: 'f', name: '2023', photos: 2 }], photos: 0, source: 's' },
      'GET /api/v1/folders/c': { id: 'c', name: '2024', path: [{ id: 'a', name: 'Photos' }], folders: [{ id: 'd', name: 'Hel', photos: 3 }], photos: 0, source: 's' },
      'GET /api/v1/folders': { folders: [source] },
      'GET /api/v1/sources/s/selection': state,
      'POST /api/v1/sources/s/selection/preview': { evaluation: { hidden: 3 }, leaving: [], coming: [] },
      'POST /api/v1/sources/s/selection': { policy: { id: 'new' }, created: true },
      'POST /api/v1/sources/s/selection/new/activate': { state, activated: true },
      'POST /api/v1/sources/s/selection/old/activate': { state, activated: true }
    });
    const person = userEvent.setup();
    const page = render(FolderPage, { id: 'd' });
    await person.click(await screen.findByRole('button', { name: 'Leave this folder out' }));
    const question = within(await screen.findByRole('dialog', { name: 'Leave out “Hel”?' }));
    expect(await question.findByText(/^3 photos will leave the gallery, for everybody\./)).toBeTruthy();
    expect(server.calls('POST /api/v1/sources/s/selection')).toHaveLength(0);
    await person.click(question.getByRole('button', { name: 'Leave it out' }));
    // Nothing is left in the folder above, so it goes one further.
    await vi.waitFor(() => expect(goto).toHaveBeenCalledWith('/folders/a'));
    expect(server.calls('POST /api/v1/sources/s/selection')[0].body).toMatchObject({ definition: { rules: [rules[0], { ...rules[0], pattern: '/2024/Hel' }] } });

    await vi.waitFor(() => expect(message.text).toBe('“Hel” is left out'));
    message.actions[0].run();
    await vi.waitFor(() => expect(goto).toHaveBeenLastCalledWith('/folders/d'));
    expect(server.calls('POST /api/v1/sources/s/selection/old/activate')).toHaveLength(1);

    // The whole of it is taken away in the settings.
    page.unmount();
    const top = render(FolderPage, { id: 'a' });
    expect(await screen.findByRole('link', { name: /^2024/ })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Leave this folder out' })).toBeNull();
    top.unmount();
    server.on('GET /api/v1/folders/d', inside);
    render(FolderPage, { id: 'd' });
    expect(await screen.findByRole('link', { name: /^Beach/ })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Leave this folder out' })).toBeNull();
  });

  it('that are gone say so', async () => {
    fakeServer({ 'GET /api/v1/folders/x': status(404) });
    render(FolderPage, { id: 'x' });
    expect(await screen.findByRole('heading', { name: 'This folder is not here' })).toBeTruthy();
  });
});
