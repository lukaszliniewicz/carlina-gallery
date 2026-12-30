import { cleanup, render, screen, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { session } from '../session.svelte';
import { message } from '../ui/message.svelte';
import FolderPage from './FolderPage.svelte';

const goto = vi.hoisted(() => vi.fn());
vi.mock('$app/navigation', async (original) => ({ ...(await original()), goto }));

const top = { id: 'a', name: 'Photos' };
const rights = { may_change: true, may_receive: true };
const hel = { id: 'h', name: 'Hel', library: 'l', path: [top], folders: [{ id: 'b', name: 'Beach', photos: 3 }], photos: 0, ...rights };
const photos = { ...top, library: 'l', path: [], folders: [{ id: 'h', name: 'Hel', photos: 3 }, { id: 'o', name: 'Older', photos: 9 }], photos: 0, ...rights };
const older = { id: 'o', name: 'Older', library: 'l', path: [top], folders: [], photos: 9, ...rights };
const outcome = { changed: 0, unchanged: 0, refused: [], refused_total: 0, pending: false };

let server: ReturnType<typeof fakeServer>;

/** Opens the menu of a folder and starts something there. */
async function choose(id: string, action: string) {
  const person = userEvent.setup();
  history.replaceState(null, '', `/folders/${id}`);
  render(FolderPage, { id });
  await person.click(await screen.findByRole('button', { name: 'More' }));
  await person.click(screen.getByRole('button', { name: action, hidden: true }));
  return { person, dialog: within(await screen.findByRole('dialog')) };
}

describe('managing folders', () => {
  beforeEach(() => {
    goto.mockReset().mockImplementation((page: string) => history.replaceState(null, '', page));
    message.close();
    session.signedIn(signedIn());
    session.config = { ...session.config!, manage_files: true, source_management_enabled: false };
    server = fakeServer({
      'GET /api/v1/folders/a': photos, 'GET /api/v1/folders/h': hel, 'GET /api/v1/folders/o': older,
      'GET /api/v1/folders': { folders: [{ ...top, library: 'l', kind: 'server', photos: 12 }] }
    });
  });

  it('makes a new one and goes there', async () => {
    server.on('POST /api/v1/folders', { folder: 'n', change: 'c1' });
    const { person, dialog } = await choose('h', 'New folder');
    const create = dialog.getByRole('button', { name: 'Create' });
    expect(create.hasAttribute('disabled')).toBe(true);
    await person.type(dialog.getByRole('textbox', { name: 'Name' }), ' Evening ');
    await person.click(create);
    await vi.waitFor(() => expect(goto).toHaveBeenCalledWith('/folders/n'));
    expect(server.calls('POST /api/v1/folders')[0].body).toEqual({ in: 'h', name: 'Evening' });
    await vi.waitFor(() => expect(message.text).toBe('Folder “Evening” created'));

    server.on('POST /api/v1/changes/c1/undo', outcome);
    message.actions[0].run();
    await vi.waitFor(() => expect(goto).toHaveBeenLastCalledWith('/folders/h'));
    expect(message.text).toBe('Everything is as it was before.');
  });

  it('keeps the dialog when a name is taken', async () => {
    server.on('PATCH /api/v1/folders/h', () => status(409, { error: { code: 'name_taken', message: '' } }));
    const { person, dialog } = await choose('h', 'Rename');
    const name = dialog.getByRole('textbox', { name: 'Name' }) as HTMLInputElement;
    expect(name.value).toBe('Hel');
    expect(dialog.getByRole('button', { name: 'Rename' }).hasAttribute('disabled')).toBe(true);
    await person.clear(name);
    await person.type(name, 'Older');
    await person.click(dialog.getByRole('button', { name: 'Rename' }));
    expect(await dialog.findByText('There is already something with this name.')).toBeTruthy();

    server.on('PATCH /api/v1/folders/h', () => status(409, { error: { code: 'folder_no_answer', message: '' } }));
    await person.click(dialog.getByRole('button', { name: 'Rename' }));
    expect(await dialog.findByText(/^Nextcloud did not say whether it has done this\./)).toBeTruthy();

    // The same folder can get a new page, and otherwise its page is brought up to date.
    server.on('PATCH /api/v1/folders/h', { folder: 'h', change: 'c2' });
    await person.type(name, ' still');
    await person.click(dialog.getByRole('button', { name: 'Rename' }));
    await vi.waitFor(() => expect(message.text).toBe('“Hel” is now called “Older still”'));
    expect(server.calls('GET /api/v1/folders/h').length).toBeGreaterThan(1);
  });

  it('moves one, but not to where it is or into itself', async () => {
    server.on('PATCH /api/v1/folders/h', { folder: 'h', change: 'c3' });
    const { person, dialog } = await choose('h', 'Move');
    const move = await dialog.findByRole('button', { name: 'Move to “Photos”' });
    expect(move.hasAttribute('disabled')).toBe(true);
    expect(dialog.queryByRole('button', { name: 'Hel' })).toBeNull();
    await person.click(dialog.getByRole('button', { name: 'Older' }));
    await person.click(await dialog.findByRole('button', { name: 'Move to “Older”' }));
    await vi.waitFor(() => expect(message.text).toBe('“Hel” is now in “Older”'));
    expect(server.calls('PATCH /api/v1/folders/h')[0].body).toEqual({ in: 'o' });
  });

  it('says what goes to the trash with it, also when that has just changed', async () => {
    const contents = (photos: number, other_files: number) => () =>
      status(409, { photos, other_files, folders: 1, error: { code: 'not_confirmed', message: '' } });
    server.on('POST /api/v1/folders/h/trash', contents(3, 2));
    const { person, dialog } = await choose('h', 'Move to the trash');
    expect(await dialog.findByText(/^With it go 3 photos and 1 folder, for everybody\./)).toBeTruthy();
    expect(dialog.getByText(/^2 other files go along\./)).toBeTruthy();
    expect(server.calls('POST /api/v1/folders/h/trash')[0].body).toEqual({});

    server.on('POST /api/v1/folders/h/trash', contents(4, 0));
    await person.click(dialog.getByRole('button', { name: 'Move to the trash' }));
    expect(await dialog.findByText(/^With it go 4 photos/)).toBeTruthy();
    expect(dialog.getByRole('alert').textContent).toBe('Something in the folder has changed in the meantime. Look at the numbers again.');

    server.on('POST /api/v1/folders/h/trash', { change: 'c4', photos: 4, other_files: 0 });
    await person.click(dialog.getByRole('button', { name: 'Move to the trash' }));
    await vi.waitFor(() => expect(goto).toHaveBeenCalledWith('/folders/a'));
    expect(server.calls('POST /api/v1/folders/h/trash')[2].body).toEqual({ photos: 4, other_files: 0 });
    expect(message.text).toBe('“Hel” is in the trash');
    // The page would say that the folder is gone, until the next one opens.
    expect(server.calls('GET /api/v1/folders/h')).toHaveLength(1);
  });

  it('stays in the parent folder if a folder does not come back from the trash', async () => {
    server.on('POST /api/v1/folders/h/trash', () => status(409, { photos: 3, other_files: 0, folders: 1, error: { code: 'not_confirmed', message: '' } }));
    const { person, dialog } = await choose('h', 'Move to the trash');
    await dialog.findByText(/^With it go 3 photos/);
    server.on('POST /api/v1/folders/h/trash', { change: 'c4', photos: 3, other_files: 0 });
    await person.click(dialog.getByRole('button', { name: 'Move to the trash' }));
    await vi.waitFor(() => expect(message.text).toBe('“Hel” is in the trash'));
    server.on('POST /api/v1/changes/c4/undo', () => status(409, { error: { code: 'name_taken', message: '' } }));
    message.actions[0].run();
    await vi.waitFor(() => expect(message.text).toBe('There is already something with this name.'));
    expect(goto.mock.calls).toEqual([['/folders/a']]);
  });

  it('leaves the page and the next dialog alone if somebody has closed the one of a change', async () => {
    for (const [action, dialogName] of [['Rename', 'Rename “Hel”'], ['New folder', 'New folder in “Hel”']]) {
      const { promise, resolve } = Promise.withResolvers<void>();
      server.on('PATCH /api/v1/folders/h', async () => { await promise; return { folder: 'h', change: 'c5' }; });
      server.on('POST /api/v1/folders', async () => { await promise; return { folder: 'n', change: 'c6' }; });
      const { person, dialog } = await choose('h', action);
      const name = dialog.getByRole('textbox', { name: 'Name' });
      await person.clear(name);
      await person.type(name, 'Evening');
      await person.click(dialog.getByRole('button', { name: action === 'Rename' ? 'Rename' : 'Create' }));
      await person.click(dialog.getByRole('button', { name: 'Cancel' }));
      expect(screen.queryByRole('dialog', { name: dialogName })).toBeNull();
      await person.click(screen.getByRole('button', { name: 'Move', hidden: true }));
      const asked = server.calls('GET /api/v1/folders/h').length;
      resolve();
      await vi.waitFor(() => expect(message.text).toMatch(/Evening”/));
      expect(screen.getByRole('dialog', { name: 'Move “Hel”' })).toBeTruthy();
      expect(goto).not.toHaveBeenCalled();
      expect(server.calls('GET /api/v1/folders/h').length).toBeGreaterThan(asked);
      cleanup();
      message.close();
    }
  });

  it('says that a folder is gone that goes to the trash after somebody has closed the question', async () => {
    const { promise, resolve } = Promise.withResolvers<void>();
    server.on('POST /api/v1/folders/h/trash', () => status(409, { photos: 3, other_files: 0, folders: 1, error: { code: 'not_confirmed', message: '' } }));
    const { person, dialog } = await choose('h', 'Move to the trash');
    await dialog.findByText(/^With it go 3 photos/);
    server.on('POST /api/v1/folders/h/trash', async () => { await promise; return { change: 'c4', photos: 3, other_files: 0 }; });
    await person.click(dialog.getByRole('button', { name: 'Move to the trash' }));
    await person.click(dialog.getByRole('button', { name: 'Cancel' }));
    server.on('GET /api/v1/folders/h', status(404));
    resolve();
    expect(await screen.findByRole('heading', { name: 'This folder is not here' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'More' })).toBeNull();
    expect(goto).not.toHaveBeenCalled();

    server.on('POST /api/v1/changes/c4/undo', outcome);
    server.on('GET /api/v1/folders/h', hel);
    await person.click(await screen.findByRole('button', { name: 'Undo' }));
    expect(await screen.findByRole('link', { name: /^Beach/ })).toBeTruthy();
  });

  it('keeps what is in a folder while the server has a problem', async () => {
    const { promise, resolve } = Promise.withResolvers<void>();
    server.on('PATCH /api/v1/folders/h', async () => { await promise; return { folder: 'h', change: 'c5' }; });
    const { person, dialog } = await choose('h', 'Rename');
    await person.type(dialog.getByRole('textbox', { name: 'Name' }), ' 2');
    await person.click(dialog.getByRole('button', { name: 'Rename' }));
    await person.click(dialog.getByRole('button', { name: 'Cancel' }));
    server.on('GET /api/v1/folders/h', status(503));
    resolve();
    await vi.waitFor(() => expect(message.text).toMatch(/Hel 2”/));
    await vi.waitFor(() => expect(server.calls('GET /api/v1/folders/h')).toHaveLength(2));
    expect(screen.getByRole('link', { name: /^Beach/ })).toBeTruthy();
  });

  it('says what has gone wrong after somebody has closed the dialog', async () => {
    const { promise, resolve } = Promise.withResolvers<void>();
    server.on('PATCH /api/v1/folders/h', async () => { await promise; return status(409, { error: { code: 'name_taken', message: '' } }); });
    const { person, dialog } = await choose('h', 'Rename');
    await person.type(dialog.getByRole('textbox', { name: 'Name' }), ' 2');
    await person.click(dialog.getByRole('button', { name: 'Rename' }));
    await person.click(dialog.getByRole('button', { name: 'Cancel' }));
    resolve();
    await vi.waitFor(() => expect(message.text).toBe('There is already something with this name.'));
  });

  it('stays in a folder that somebody has opened while a new one was made', async () => {
    const { promise, resolve } = Promise.withResolvers<void>();
    server.on('POST /api/v1/folders', async () => { await promise; return { folder: 'n', change: 'c7' }; });
    server.on('GET /api/v1/folders/n', { ...older, id: 'n', name: 'Evening', path: [top], photos: 0 });
    const { person, dialog } = await choose('h', 'Move');
    await dialog.findByRole('button', { name: 'Move to “Photos”' });
    await person.click(dialog.getByRole('button', { name: 'New folder' }));
    await person.type(dialog.getByRole('textbox', { name: /^New folder/ }), 'Evening');
    await person.click(dialog.getByRole('button', { name: 'Create' }));
    await person.click(dialog.getByRole('button', { name: 'Older' }));
    await dialog.findByRole('button', { name: 'Move to “Older”' });
    resolve();
    await new Promise((done) => setTimeout(done, 20));
    expect(server.calls('GET /api/v1/folders/n')).toHaveLength(0);
    expect(dialog.getByRole('button', { name: 'Move to “Older”' })).toBeTruthy();
  });

  it('leaves the chosen folder where it is', async () => {
    const page = render(FolderPage, { id: 'a' });
    await userEvent.click(await screen.findByRole('button', { name: 'More' }));
    const names = () => [...document.querySelectorAll('#folder-menu button')].map((button) => button.textContent?.trim());
    expect(names()).toEqual(['New folder', 'What has been changed']);
    page.unmount();

    // Somebody who may only sort their own photos sees what has become of them.
    server.on('GET /api/v1/folders/h', { ...hel, may_change: undefined });
    render(FolderPage, { id: 'h' });
    await screen.findByRole('button', { name: 'More' });
    expect(names()).toEqual(['What has been changed']);
  });

  it('says how photos come into an empty one', async () => {
    server.on('GET /api/v1/folders/h', { ...hel, folders: [] });
    render(FolderPage, { id: 'h' });
    expect(await screen.findByRole('heading', { name: 'There is no photo here yet' })).toBeTruthy();
    expect(screen.getByText('Upload some into this folder, or move photos here from another one.')).toBeTruthy();
  });

  it('shows photos that come into an empty one', async () => {
    vi.useFakeTimers();
    onTestFinished(() => void vi.useRealTimers());
    server.on('GET /api/v1/folders/h', { ...hel, folders: [] });
    render(FolderPage, { id: 'h' });
    await vi.waitFor(() => expect(screen.getByRole('heading', { name: 'There is no photo here yet' })).toBeTruthy());
    server.on('GET /api/v1/folders/h', hel);
    await vi.advanceTimersByTimeAsync(5000);
    expect(screen.getByRole('link', { name: /^Beach/ })).toBeTruthy();
    const asked = server.calls('GET /api/v1/folders/h').length;
    await vi.advanceTimersByTimeAsync(20_000);
    expect(server.calls('GET /api/v1/folders/h')).toHaveLength(asked);
  });

  it('waits for a slow answer about an empty one', async () => {
    vi.useFakeTimers();
    onTestFinished(() => void vi.useRealTimers());
    server.on('GET /api/v1/folders/h', { ...hel, folders: [] });
    render(FolderPage, { id: 'h' });
    await vi.waitFor(() => expect(screen.getByRole('heading', { name: 'There is no photo here yet' })).toBeTruthy());
    server.on('GET /api/v1/folders/h', async () => { await new Promise((done) => setTimeout(done, 7000)); return hel; });
    await vi.advanceTimersByTimeAsync(13_000);
    expect(screen.getByRole('link', { name: /^Beach/ })).toBeTruthy();
    expect(server.calls('GET /api/v1/folders/h')).toHaveLength(2);
  });
});
