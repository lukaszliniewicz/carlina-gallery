import { render, screen, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer } from '../../test/fake-server';
import { monthOfPhotos, summary } from '../../test/photos';
import { only } from './actions';
import type { Photo } from './api';
import Asking from './Asking.svelte';
import { PhotoList } from './list.svelte';
import { message } from '../ui/message.svelte';

const photos = monthOfPhotos('2024-07', 3);
const [photo] = photos;
const rights = { may_receive: true };
const hel = { id: 'h', name: 'Hel', library: 'l', path: [{ id: 'a', name: 'Photos' }], folders: [], photos: 3, ...rights };
const top = { id: 'a', name: 'Photos', library: 'l', path: [], folders: [{ id: 'h', name: 'Hel', photos: 3 }, { id: 'o', name: 'Older', photos: 9 }], photos: 0 };
const older = { ...hel, id: 'o', name: 'Older' };
const outcome = { changed: 1, unchanged: 0, refused: [], refused_total: 0, pending: false, id: 'c1' };
const changes = 'POST /api/v1/photos/changes';

let server: ReturnType<typeof fakeServer>;
let list: PhotoList;

async function open(selection: object) {
  list = new PhotoList({ selection } as never);
  await list.refresh();
  list.want(list.blocks);
  await vi.waitFor(() => expect(list.present).toHaveLength(3));
}

function ask(question: 'folder' | 'name', about: Photo[] = [photo], count = about.length) {
  const onclose = vi.fn();
  const leave = vi.fn();
  render(Asking, { props: { question, list, target: { ...only(photo), leave }, count, photos: about, onclose } });
  return { onclose, leave, person: userEvent.setup(), dialog: within(screen.getByRole('dialog')) };
}

describe('the file of a photo', () => {
  beforeEach(() => {
    message.close();
    server = fakeServer({
      'GET /api/v1/photos/months': { months: [summary('2024-07', photos)], undated: { photos: 0, width: 0 } },
      'GET /api/v1/photos': { photos, next: null },
      [`GET /api/v1/photos/${encodeURIComponent(photo.id)}`]: { photo, file: { type: 'image/jpeg', size: 1, folder: { id: 'h', path: 'Hel' } }, tags: [], albums: [], may: { change: true, files: true } },
      'GET /api/v1/folders/a': top, 'GET /api/v1/folders/h': hel, 'GET /api/v1/folders/o': older,
      [changes]: { ...outcome, along: 2 }
    });
    return () => list.close();
  });

  it('goes into another folder, with what belongs to it, and back', async () => {
    await open({ folder: 'h' });
    const { person, dialog, onclose } = ask('folder');
    // The folder of the photo has no others in it, so the one above is open. Nobody may put photos there.
    expect((await dialog.findByRole('button', { name: 'Move to “Photos”' })).hasAttribute('disabled')).toBe(true);
    expect(dialog.queryByRole('button', { name: 'New folder' })).toBeNull();
    // It is there already.
    await person.click(dialog.getByRole('button', { name: 'Hel' }));
    expect((await dialog.findByRole('button', { name: 'Move to “Hel”' })).hasAttribute('disabled')).toBe(true);
    await person.click(dialog.getByRole('button', { name: 'Photos' }));
    await person.click(await dialog.findByRole('button', { name: 'Older' }));
    await person.click(dialog.getByRole('checkbox', { name: /^Add a number/ }));
    await person.click(await dialog.findByRole('button', { name: 'Move to “Older”' }));
    await vi.waitFor(() => expect(onclose).toHaveBeenCalledWith(true));
    expect(server.calls(changes)[0].body).toEqual({ photos: [photo.id], change: { move: { to: 'o', number: false } } });
    expect(message.text).toBe('1 photo moved to “Older”, together with 2 other files');

    server.on('POST /api/v1/changes/c1/undo', { ...outcome, id: undefined });
    message.actions[0].run();
    await vi.waitFor(() => expect(message.text).toBe('Everything is as it was before.'));
    expect(server.calls(changes)).toHaveLength(1);
  });

  it('leads back to the photo that has moved, and not to the one that the viewer has gone on to', async () => {
    await open({ folder: 'h' });
    const [back, next] = [vi.fn(), vi.fn()];
    const props = { question: 'folder' as const, list, count: 1, photos: [photo], onclose: vi.fn() };
    const leave = () => void view.rerender({ target: { ...only(photos[1]), back: next } });
    const view = render(Asking, { props: { ...props, target: { ...only(photo), leave, back } } });
    const person = userEvent.setup();
    await person.click(await screen.findByRole('button', { name: 'Older' }));
    await person.click(await screen.findByRole('button', { name: 'Move to “Older”' }));
    await vi.waitFor(() => expect(props.onclose).toHaveBeenCalledWith(true));
    server.on('POST /api/v1/changes/c1/undo', { ...outcome, id: undefined });
    message.actions[0].run();
    await vi.waitFor(() => expect(back.mock.calls.length + next.mock.calls.length).toBe(1));
    expect(next).not.toHaveBeenCalled();
  });

  it('stays in a list that has photos of many folders', async () => {
    await open({ folder: 'a', subfolders: true });
    const { person, dialog, onclose, leave } = ask('folder', photos);
    // Some of them can be somewhere else, so this folder can be chosen.
    await person.click(await dialog.findByRole('button', { name: 'Hel' }));
    await person.click(await dialog.findByRole('button', { name: 'Move to “Hel”' }));
    await vi.waitFor(() => expect(onclose).toHaveBeenCalledWith(true));
    expect(leave).not.toHaveBeenCalled();
    expect(server.calls(changes)[0].body).toEqual({ photos: [photo.id], change: { move: { to: 'h', number: true } } });
  });

  it('leaves a list with the folders below one if it goes somewhere else', async () => {
    await open({ folder: 'h', subfolders: true });
    const { person, dialog, onclose, leave } = ask('folder');
    await person.click(await dialog.findByRole('button', { name: 'Older' }));
    await person.click(await dialog.findByRole('button', { name: 'Move to “Older”' }));
    await vi.waitFor(() => expect(onclose).toHaveBeenCalledWith(true));
    expect(leave).toHaveBeenCalledOnce();
  });

  it('can go into the folder that is open first if nobody knows where it is', async () => {
    server.on('GET /api/v1/folders', { folders: [{ id: 'o', name: 'Older', library: 'l', kind: 'server', photos: 9, may_receive: true }] });
    server.on('GET /api/v1/folders/o', { ...older, path: [], folders: [{ id: 'h', name: 'Hel', photos: 3 }] });
    await open({});
    const { person, dialog, onclose } = ask('folder', [], 1);
    await person.click(await dialog.findByRole('button', { name: 'Move to “Older”' }));
    await vi.waitFor(() => expect(onclose).toHaveBeenCalledWith(true));
    expect(server.calls(changes)[0].body).toEqual({ photos: [photo.id], change: { move: { to: 'o', number: true } } });
  });

  it('is called what somebody has sent, not what they write after that', async () => {
    await open({});
    const { promise, resolve } = Promise.withResolvers<void>();
    server.on(changes, async () => { await promise; return outcome; });
    const { person, dialog, onclose } = ask('name');
    const name = dialog.getByRole('textbox', { name: 'Name' });
    await person.clear(name);
    await person.type(name, 'Beach');
    await person.click(dialog.getByRole('button', { name: 'Rename' }));
    await person.type(name, ' or not');
    resolve();
    await vi.waitFor(() => expect(onclose).toHaveBeenCalledWith(true));
    expect(message.text).toBe('The file is now called “Beach.jpg”');
  });

  it('gets another name and keeps its ending', async () => {
    await open({});
    const { person, dialog, onclose } = ask('name');
    const name = dialog.getByRole('textbox', { name: 'Name' }) as HTMLInputElement;
    expect(name.value + '.jpg').toBe(photo.name);
    await person.clear(name);
    await person.type(name, 'Beach');
    await person.click(dialog.getByRole('button', { name: 'Rename' }));
    await vi.waitFor(() => expect(onclose).toHaveBeenCalledWith(true));
    expect(server.calls(changes)[0].body).toEqual({ photos: [photo.id], change: { rename: { name: 'Beach' } } });
    expect(message.text).toBe('The file is now called “Beach.jpg”');
  });
});
