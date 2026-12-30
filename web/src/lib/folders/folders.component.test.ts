import { cleanup, render, screen, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest';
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

  it('take photos also if the gallery could not say so at first', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    onTestFinished(() => void vi.useRealTimers());
    session.config = { ...session.config!, browser_upload_enabled: true };
    const server = fakeServer({
      'GET /api/v1/uploads/destinations': status(503), 'GET /api/v1/folders': status(503),
      'GET /api/v1/folders/a': { id: 'a', name: 'Photos', path: [], folders: [{ id: 'd', name: 'Hel', photos: 1 }], photos: 0 }
    });
    render(FolderPage, { id: 'a' });
    expect(await screen.findByRole('link', { name: /^Hel/ })).toBeTruthy();
    expect(screen.queryByRole('button', { name: /Upload/ })).toBeNull();
    server.on('GET /api/v1/uploads/destinations', { destinations: [{ library: source.library, folder: 'a', name: 'Photos' }], limits: { max_bytes: 1, max_concurrency: 1 } });
    server.on('GET /api/v1/folders', { folders: [source, { ...source, id: 'b' }] });
    await vi.advanceTimersByTimeAsync(5100);
    expect(await screen.findByRole('button', { name: /Upload/ })).toBeTruthy();
    expect(screen.getByRole('link', { name: 'All folders' })).toBeTruthy();
  });

  describe('that are left out', () => {
    const above = (photos: number) => ({ id: 'c', name: '2024', path: [{ id: 'a', name: 'Photos' }], folders: photos ? [{ id: 'd', name: 'Hel', photos }] : [], photos: 0, source: 's' });
    const now = (id: string, generation: number) => ({
      selection_generation: generation, policies: [], active_policy: { id, name: 'Folders', default_action: 'include', case_mode: 'sensitive', rules: [] }
    });
    const activate = 'POST /api/v1/sources/s/selection/new/activate';
    const back = 'POST /api/v1/sources/s/selection/old/activate';
    const serve = (routes: Record<string, unknown>) => fakeServer({
      'GET /api/v1/folders/d': { id: 'd', name: 'Hel', path: [{ id: 'a', name: 'Photos' }, { id: 'c', name: '2024' }], folders: [{ id: 'e', name: 'Beach', photos: 3 }], photos: 0, source: 's' },
      'GET /api/v1/folders/a': { id: 'a', name: 'Photos', path: [], folders: [{ id: 'c', name: '2024', photos: 3 }, { id: 'f', name: '2023', photos: 2 }], photos: 0, source: 's' },
      'GET /api/v1/folders/c': above(3), 'GET /api/v1/folders': { folders: [source] },
      'GET /api/v1/sources/s/selection': now('old', 4),
      'POST /api/v1/sources/s/selection/preview': { evaluation: { hidden: 3 }, leaving: [], coming: [] },
      'POST /api/v1/sources/s/selection': { policy: { id: 'new' }, created: true },
      ...routes
    });
    async function ask() {
      session.config = { ...session.config!, source_management_enabled: true };
      goto.mockClear();
      message.close();
      const person = userEvent.setup();
      render(FolderPage, { id: 'd' });
      await person.click(await screen.findByRole('button', { name: 'Leave this folder out' }));
      const question = within(await screen.findByRole('dialog'));
      await question.findByText(/^3 photos will leave/);
      return { person, question, confirm: () => person.click(question.getByRole('button', { name: 'Leave it out' })) };
    }

    it('come back also while the gallery still goes through many photos, or after that', async () => {
      const activation = { id: 'w', state: 'queued' };
      const server = serve({
        [activate]: status(202, { state: now('old', 4), activated: false, activation }),
        'POST /api/v1/sources/s/selection/activations/w/cancel': now('old', 4),
        [back]: status(202, { state: now('new', 5), activated: false, activation: { id: 'x', state: 'queued' } })
      });
      const { confirm } = await ask();
      await confirm();
      await vi.waitFor(() => expect(message.text).toBe('The photos in “Hel” leave the gallery in a moment'));
      // They are still in the folder above, which has no others.
      expect(goto).toHaveBeenLastCalledWith('/folders/a');
      const [undo] = message.actions;
      undo.run();
      await vi.waitFor(() => expect(goto).toHaveBeenLastCalledWith('/folders/d'));
      expect(server.calls(back)).toHaveLength(0);

      server.on('POST /api/v1/sources/s/selection/activations/w/cancel', () => status(409));
      server.on('GET /api/v1/sources/s/selection', now('new', 5));
      undo.run();
      await vi.waitFor(() => expect(message.text).toBe('The photos in “Hel” come back in a moment'));
      expect(server.calls(back)[0].body).toEqual({ expected_generation: 5 });
    });

    it('stay as somebody else has chosen since', async () => {
      const server = serve({ [activate]: { state: now('new', 5), activated: true } });
      const { confirm } = await ask();
      await confirm();
      await vi.waitFor(() => expect(message.text).toBe('“Hel” is left out'));
      server.on('GET /api/v1/sources/s/selection', now('another', 6));
      message.actions[0].run();
      await vi.waitFor(() => expect(message.text).toBe('Somebody else has changed what is left out since then, so it stays as it is now.'));
      expect(server.calls(back)).toHaveLength(0);
    });

    it('stay also if somebody else has chosen the same since, or something else after stopping it', async () => {
      const server = serve({ [activate]: { state: now('new', 5), activated: true } });
      const { confirm } = await ask();
      await confirm();
      await vi.waitFor(() => expect(message.text).toBe('“Hel” is left out'));
      server.on('GET /api/v1/sources/s/selection', now('new', 7));
      message.actions[0].run();
      await vi.waitFor(() => expect(message.text).toContain('Somebody else has changed what is left out since then'));
      expect(server.calls(back)).toHaveLength(0);
      cleanup();

      server.on('GET /api/v1/sources/s/selection', now('old', 4));
      server.on(activate, status(202, { state: now('old', 4), activated: false, activation: { id: 'w', state: 'queued' } }));
      server.on('POST /api/v1/sources/s/selection/activations/w/cancel', now('another', 5));
      await (await ask()).confirm();
      await vi.waitFor(() => expect(message.text).toContain('leave the gallery in a moment'));
      goto.mockClear();
      message.actions[0].run();
      await vi.waitFor(() => expect(message.text).toContain('Somebody else has changed what is left out since then'));
      expect(goto).not.toHaveBeenCalled();
      expect(server.calls(back)).toHaveLength(0);
    });

    it('can come back at once, however long the folders above take', async () => {
      const slow = Promise.withResolvers<unknown>();
      const server = serve({ [activate]: { state: now('new', 5), activated: true } });
      const { confirm } = await ask();
      server.on('GET /api/v1/folders', () => slow.promise);
      await confirm();
      await new Promise((resolve) => setTimeout(resolve, 20));
      // Nothing has happened yet, so there is nothing to take back.
      expect(server.calls(activate)).toHaveLength(0);
      slow.resolve({ folders: [source] });
      await vi.waitFor(() => expect(server.calls(activate)).toHaveLength(1));
      server.on('GET /api/v1/folders', () => new Promise(() => {}));
      server.on('GET /api/v1/folders/a', () => new Promise(() => {}));
      await vi.waitFor(() => expect(message.actions).toHaveLength(1));
    });

    it('are counted again when somebody else has changed the rules in between', async () => {
      const server = serve({ [activate]: () => status(409) });
      const { question, confirm } = await ask();
      server.on('GET /api/v1/sources/s/selection', now('another', 5));
      server.on('POST /api/v1/sources/s/selection/preview', { evaluation: { hidden: 2 }, leaving: [], coming: [] });
      await confirm();
      expect((await question.findByRole('alert')).textContent).toBe('Somebody else has just changed what is left out. Look at the number again before you go on.');
      expect(question.getByText(/^2 photos will leave/)).toBeTruthy();
      expect(server.calls(activate)[0].body).toEqual({ expected_generation: 4 });
      server.on(activate, { state: now('new', 6), activated: true });
      await confirm();
      await vi.waitFor(() => expect(message.text).toBe('“Hel” is left out'));
      expect(server.calls(activate)[1].body).toEqual({ expected_generation: 5 });
    });

    it('stay if somebody closes the question in time, and lead nowhere if it is too late', async () => {
      const saved = Promise.withResolvers<unknown>();
      const server = serve({ 'POST /api/v1/sources/s/selection': () => saved.promise, [activate]: { state: now('new', 5), activated: true } });
      const first = await ask();
      await first.confirm();
      await first.person.click(first.question.getByRole('button', { name: 'Cancel' }));
      saved.resolve({ policy: { id: 'new' }, created: true });
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(server.calls(activate)).toHaveLength(0);
      cleanup();

      const done = Promise.withResolvers<unknown>();
      server.on('POST /api/v1/sources/s/selection', { policy: { id: 'new' }, created: true });
      server.on(activate, () => done.promise);
      const second = await ask();
      await second.confirm();
      await vi.waitFor(() => expect(server.calls(activate)).toHaveLength(1));
      await second.person.click(second.question.getByRole('button', { name: 'Cancel' }));
      done.resolve({ state: now('new', 5), activated: true });
      await vi.waitFor(() => expect(message.text).toBe('“Hel” is left out'));
      expect(goto).not.toHaveBeenCalled();
    });
  });

  it('can be left out, with a way back, by those who may', async () => {
    session.config = { ...session.config!, source_management_enabled: true };
    const inside = { id: 'd', name: 'Hel', path: [{ id: 'a', name: 'Photos' }, { id: 'c', name: '2024' }], folders: [{ id: 'e', name: 'Beach', photos: 3 }], photos: 0 };
    const rules = [{ action: 'exclude', matcher: 'prefix', pattern: '/Work' }];
    const state = { active_policy: { id: 'old', name: 'Folders', default_action: 'include', case_mode: 'sensitive', rules }, policies: [], selection_generation: 4 };
    const top = (photos: number) => ({ id: 'a', name: 'Photos', path: [], folders: [...(photos ? [{ id: 'c', name: '2024', photos }] : []), { id: 'f', name: '2023', photos: 2 }], photos: 0, source: 's' });
    const server = fakeServer({
      'GET /api/v1/folders/d': { ...inside, source: 's' },
      'GET /api/v1/folders/a': top(3),
      'GET /api/v1/folders/c': { id: 'c', name: '2024', path: [{ id: 'a', name: 'Photos' }], folders: [{ id: 'd', name: 'Hel', photos: 3 }], photos: 0, source: 's' },
      'GET /api/v1/folders': { folders: [source] },
      'GET /api/v1/sources/s/selection': state,
      'POST /api/v1/sources/s/selection/preview': { evaluation: { hidden: 3 }, leaving: [], coming: [] },
      'POST /api/v1/sources/s/selection': { policy: { id: 'new' }, created: true },
      'POST /api/v1/sources/s/selection/new/activate': () => {
        // A folder without photos is not in the list, and has no page.
        server.on('GET /api/v1/folders/a', top(0));
        server.on('GET /api/v1/folders/c', () => status(404));
        server.on('GET /api/v1/sources/s/selection', { ...state, active_policy: { ...state.active_policy, id: 'new' }, selection_generation: 5 });
        return { state, activated: true };
      },
      'POST /api/v1/sources/s/selection/old/activate': () => {
        server.on('GET /api/v1/folders/a', top(3));
        return { state, activated: true };
      }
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
    expect(server.calls('GET /api/v1/folders/c')).toHaveLength(0);
    expect(server.calls('POST /api/v1/sources/s/selection')[0].body).toMatchObject({ definition: { rules: [rules[0], { ...rules[0], pattern: '/2024/Hel' }] } });

    await vi.waitFor(() => expect(message.text).toBe('“Hel” is left out'));
    message.actions[0].run();
    await vi.waitFor(() => expect(goto).toHaveBeenLastCalledWith('/folders/d'));
    expect(server.calls('POST /api/v1/sources/s/selection/old/activate').map(({ body }) => body)).toEqual([{ expected_generation: 5 }]);

    // The whole of it is taken away in the settings.
    page.unmount();
    const above = render(FolderPage, { id: 'a' });
    expect(await screen.findByRole('link', { name: /^2024/ })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Leave this folder out' })).toBeNull();
    above.unmount();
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
