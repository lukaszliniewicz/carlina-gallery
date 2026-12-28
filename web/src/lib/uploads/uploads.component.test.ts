import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { APIError } from '../auth';
import { folders } from '../folders/doing.svelte';
import { session } from '../session.svelte';
import * as api from './api';
import UploadPanel from './UploadPanel.svelte';
import { uploads } from './uploads.svelte';

const library = signedIn().memberships[0].library_id;
const files = (...names: string[]) => names.map((name) => new File(['photo'], name, { type: 'image/jpeg' }));
const limits = { max_bytes: 1000, max_concurrency: 2 };

let server: ReturnType<typeof fakeServer>;
let send = vi.spyOn(api, 'send');

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  session.signedIn(signedIn());
  session.config = { ...session.config!, browser_upload_enabled: true };
  HTMLDialogElement.prototype.showModal = function () { this.open = true; };
  localStorage.clear();
  server = fakeServer({
    'GET /api/v1/uploads/destinations': { destinations: [{ library }, { library, folder: 'f', name: 'Photos' }], limits },
    'GET /api/v1/uploads/ready': { upload_id: 'ready', state: 'ready' }
  });
  send.mockReset().mockResolvedValue({ upload_id: 'ready', state: 'inspecting' });
  return async () => {
    uploads.stop();
    uploads.clear();
    await vi.advanceTimersByTimeAsync(3000);
    vi.useRealTimers();
  };
});

describe('uploads', () => {
  it('send a few files at a time, and say when all have arrived', async () => {
    let under = 0;
    let most = 0;
    send.mockImplementation(async () => {
      most = Math.max(most, ++under);
      await new Promise((resolve) => setTimeout(resolve, 10));
      under--;
      return { upload_id: 'ready', state: 'inspecting' };
    });
    render(UploadPanel);
    uploads.add(files('a.jpg', 'b.jpg', 'c.jpg', 'd.jpg', 'e.jpg'), { library }, limits);
    expect(await screen.findByText('0 of 5 photos uploaded')).toBeTruthy();
    await vi.advanceTimersByTimeAsync(2000);
    expect(await screen.findByText('5 photos uploaded')).toBeTruthy();
    expect(most).toBe(2);
  });

  it('try again by themselves with the same key when the connection fails', async () => {
    send.mockRejectedValueOnce(new APIError('no connection', 0, 'no_connection')).mockRejectedValueOnce(new APIError('busy', 429, 'upload_busy'))
      .mockRejectedValueOnce(new APIError('half', 400, 'upload_interrupted'));
    uploads.add(files('a.jpg'), { library }, limits);
    await vi.advanceTimersByTimeAsync(25_000);
    expect(uploads.done).toBe(1);
    expect(send).toHaveBeenCalledTimes(4);
    expect(new Set(send.mock.calls.map(([, , key]) => key)).size).toBe(1);
  });

  it('say what is wrong with a file, and go on with the others', async () => {
    send.mockRejectedValueOnce(new APIError('no photo', 422, 'invalid_upload_content'));
    render(UploadPanel);
    uploads.add([...files('text.jpg', 'a.jpg'), new File(['x'.repeat(1001)], 'large.jpg')], { library }, limits);
    await vi.advanceTimersByTimeAsync(2000);
    expect(await screen.findByText('1 of 3 photos uploaded, and the rest was not')).toBeTruthy();
    expect(screen.getAllByRole('listitem').map(({ textContent }) => textContent)).toEqual([
      'text.jpg The gallery cannot read this kind of file.', 'large.jpg This file is larger than the gallery allows.'
    ]);
    expect(send).toHaveBeenCalledTimes(2);
  });

  it('do not ask for ever for a file that the gallery does not know any more', async () => {
    server.on('GET /api/v1/uploads/ready', status(503));
    uploads.add(files('a.jpg'), { library }, limits);
    await vi.advanceTimersByTimeAsync(60_000);
    // More and more slowly
    expect(server.calls('GET /api/v1/uploads/ready').length).toBeLessThan(12);
    expect(uploads.all[0].state).toBe('reading');
    server.on('GET /api/v1/uploads/ready', status(404));
    await vi.advanceTimersByTimeAsync(11_000);
    expect(uploads.all[0]).toMatchObject({ state: 'failed', problem: 'unknown' });
  });

  it('stop when somebody says so, but not in the middle of a page change', async () => {
    send.mockImplementation((_file, _to, _key, signal) => new Promise((_resolve, reject) => signal.addEventListener('abort', () => reject(signal.reason))));
    render(UploadPanel);
    uploads.add(files('a.jpg', 'b.jpg', 'c.jpg'), { library }, limits);
    const leaving = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(leaving);
    expect(leaving.defaultPrevented).toBe(true);
    await userEvent.setup({ advanceTimers: vi.advanceTimersByTime }).click(await screen.findByRole('button', { name: 'Stop' }));
    await vi.advanceTimersByTimeAsync(100);
    expect(uploads.all).toEqual([]);
    expect(send).toHaveBeenCalledTimes(2);
  });

  it('ask where to, and remember it', async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    render(UploadPanel);
    for (const expected of [library, 'f']) {
      uploads.asking = { files: files('a.jpg') };
      const where = await screen.findByRole<HTMLSelectElement>('combobox', { name: 'Where to' });
      expect(where.value).toBe(expected);
      await user.selectOptions(where, 'Photos, in Nextcloud');
      await user.click(screen.getByRole('button', { name: 'Upload' }));
      await vi.waitFor(() => expect(send).toHaveBeenLastCalledWith(expect.any(File), { library, folder: 'f', name: 'Photos' }, expect.any(String), expect.anything(), expect.any(Function)));
    }
  });

  it('say when a file of that name is there already', async () => {
    server.on('GET /api/v1/uploads/ready', { upload_id: 'ready', state: 'conflict' });
    uploads.add(files('a.jpg'), { library }, limits);
    await vi.advanceTimersByTimeAsync(2000);
    expect(uploads.failed[0].problem).toBe('exists');
  });

  it('do not offer another try with a file that the gallery cannot read', async () => {
    server.on('GET /api/v1/uploads/ready', { upload_id: 'ready', state: 'failed', unreadable: true });
    render(UploadPanel);
    uploads.add(files('list.txt'), { library }, limits);
    await vi.advanceTimersByTimeAsync(2000);
    expect(await screen.findByText('The gallery cannot read this kind of file.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull();
  });

  it('take files that somebody drops while the window is open', async () => {
    render(UploadPanel);
    uploads.asking = { files: [], destination: { library, folder: 'f', name: 'Photos' } };
    await screen.findByText('You can also drop them on any page of the gallery.');
    const drag = (type: string) => Object.assign(new Event(type, { bubbles: true, cancelable: true }), { dataTransfer: { files: files('a.jpg'), types: ['Files'] } });
    const over = drag('dragover');
    window.dispatchEvent(over);
    // Otherwise the browser would open the file in the place of the gallery.
    expect(over.defaultPrevented).toBe(true);
    window.dispatchEvent(drag('drop'));
    expect(await screen.findByRole('heading', { name: 'Upload 1 file' })).toBeTruthy();
    expect(uploads.asking.destination?.folder).toBe('f');
  });

  it('go on after somebody has signed in again, but not in the name of another person', async () => {
    send.mockRejectedValue(new APIError('signed out', 401, 'authentication_required'));
    render(UploadPanel);
    uploads.add([...files('a.jpg'), new File(['x'.repeat(1001)], 'large.jpg')], { library }, limits);
    await vi.advanceTimersByTimeAsync(100);
    send.mockResolvedValue({ upload_id: 'ready', state: 'inspecting' });
    await userEvent.setup({ advanceTimers: vi.advanceTimersByTime }).click(await screen.findByRole('button', { name: 'Try again' }));
    await vi.advanceTimersByTimeAsync(2000);
    expect(uploads.done).toBe(1);
    expect(send).toHaveBeenCalledTimes(2);

    session.signedIn({ ...signedIn(), user: { ...signedIn().user, id: 'somebody else' } });
    await vi.advanceTimersByTimeAsync(10);
    expect(uploads.all).toEqual([]);
  });

  it('do not show somebody what another person has chosen', async () => {
    const page = render(UploadPanel);
    uploads.asking = { files: files('a.jpg') };
    await screen.findByRole('button', { name: 'Upload' });
    // The page goes away with the session.
    page.unmount();
    const asked = server.calls('GET /api/v1/uploads/destinations').length;
    session.signedIn({ ...signedIn(), user: { ...signedIn().user, id: 'another person' } });
    render(UploadPanel);
    await vi.advanceTimersByTimeAsync(10);
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(server.calls('GET /api/v1/uploads/destinations')).toHaveLength(asked);
  });

  it('are found again when it was midnight in between', async () => {
    vi.setSystemTime(new Date('2026-12-28T23:59:59.500Z'));
    render(UploadPanel);
    uploads.add(files('a.jpg'), { library }, limits);
    await vi.advanceTimersByTimeAsync(2000);
    expect((await screen.findByRole('link', { name: 'Show them' })).getAttribute('href')).toBe('/?added=2026-12-28&added=2026-12-29');
  });

  it('let the page of a folder look again when a photo has arrived', async () => {
    const before = folders.changes;
    uploads.add(files('a.jpg'), { library, folder: 'f' }, limits);
    await vi.advanceTimersByTimeAsync(2000);
    expect(uploads.done).toBe(1);
    expect(folders.changes).toBe(before + 1);
  });

  it('do not keep a file in memory once it has been sent', async () => {
    vi.stubGlobal('XMLHttpRequest', class {
      upload = {};
      status = 202;
      responseText = '{"upload_id":"ready","state":"inspecting"}';
      onload = () => {};
      onloadend = () => {};
      open() {}
      setRequestHeader() {}
      send() { this.onload(); this.onloadend(); }
    });
    send.mockRestore();
    const { signal } = new AbortController();
    const [added, removed] = [vi.spyOn(signal, 'addEventListener'), vi.spyOn(signal, 'removeEventListener')];
    await expect(api.send(files('a.jpg')[0], { library }, 'key', signal, () => {})).resolves.toMatchObject({ upload_id: 'ready' });
    expect(removed.mock.calls.map(([, listener]) => listener)).toEqual(added.mock.calls.map(([, listener]) => listener));
    send = vi.spyOn(api, 'send');
  });

  it('are not offered to people who may only look', async () => {
    const other = signedIn();
    session.signedIn({ ...other, memberships: other.memberships.map((membership) => ({ ...membership, role: 'viewer' as const })) });
    server.on('GET /api/v1/uploads/destinations', status(500));
    render(UploadPanel);
    const drop = Object.assign(new Event('drop', { bubbles: true, cancelable: true }), { dataTransfer: { files: files('a.jpg'), types: ['Files'] } });
    window.dispatchEvent(drop);
    expect(uploads.asking).toBeUndefined();
  });
});
