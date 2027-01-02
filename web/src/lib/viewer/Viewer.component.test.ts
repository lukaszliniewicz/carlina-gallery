import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, status, type RecordedRequest } from '../../test/fake-server';
import { library, session as signedIn } from '../../test/fixtures';
import { monthOfPhotos, summary } from '../../test/photos';
import type { Details, Photo, Question } from '../photos/api';
import { PhotoList } from '../photos/list.svelte';
import { session } from '../session.svelte';
import Viewer from './Viewer.svelte';

const goto = vi.hoisted(() => vi.fn());
vi.mock('$app/navigation', async (original) => ({ ...(await original()), goto }));

const july = monthOfPhotos('2024-07', 3);
const june = monthOfPhotos('2024-06', 40);
const all = [...july, ...june];

const details = (photo: Photo): Details => ({
  photo, camera: { make: 'FUJIFILM', model: 'X-T5', iso: 200 }, taken_from: 'person',
  file: { type: 'image/jpeg', size: 8_123_456, source: 'Family photos', folder: { id: 'f', path: '2024/Hel' } },
  tags: [{ id: 't', name: 'Sea', from: 'person' }], albums: [], may: { change: true, correct: true, trash: true, download: true }
});

let server: ReturnType<typeof fakeServer>;

beforeEach(() => {
  goto.mockReset();
  // The test environment knows dialogs, but not how to show them.
  HTMLDialogElement.prototype.showModal = function () { this.open = true; };
  HTMLElement.prototype.setPointerCapture = () => {};
  vi.stubGlobal('matchMedia', () => ({ matches: true }));
  server = fakeServer({
    'GET /api/v1/photos/months': { months: [summary('2024-07', july), summary('2024-06', june)], undated: { photos: 0, width: 0 } },
    'GET /api/v1/photos': ({ query }: RecordedRequest) => ({ photos: query.get('month') === '2024-07' ? july : june, next: null, previous: null }),
    'POST /api/v1/previews/requests': { photos: [] },
    ...Object.fromEntries(all.map((photo) => [`GET /api/v1/photos/${encodeURIComponent(photo.id)}`, () => details(photo)]))
  });
});

async function open(photo: Photo, question: Question = {}) {
  const list = new PhotoList(question);
  await list.refresh();
  const onstay = vi.fn();
  const onclose = vi.fn();
  render(Viewer, { list, id: photo.id, onstay, onclose });
  await waitFor(() => expect(document.title).not.toMatch(/^Photo,/));
  return { list, onstay, onclose, user: userEvent.setup() };
}

/** One finger goes this far, and then something happens to it. */
async function swipe(x: number, y: number, then: typeof fireEvent.pointerUp) {
  const stage = document.querySelector('.stage')!;
  const finger = { pointerId: 1, pointerType: 'touch', button: 0 };
  await fireEvent.pointerDown(stage, { ...finger, clientX: 300, clientY: 100 });
  await fireEvent.pointerMove(stage, { ...finger, clientX: 300 + x, clientY: 100 + y });
  await then(stage, { ...finger, clientX: 300 + x, clientY: 100 + y });
}

const current = () => document.querySelector('.strip [aria-current]');
const position = () => [...document.querySelectorAll('.strip button')].indexOf(current()!);

describe('viewer', () => {
  it('goes from photo to photo, also into the next month, and lets the address follow', async () => {
    const { user, onstay } = await open(july[1]);
    await waitFor(() => expect(document.querySelectorAll('.strip button').length).toBeGreaterThan(10));
    expect(position()).toBe(1);
    await user.keyboard('{ArrowRight}{ArrowRight}');
    expect(position()).toBe(3);
    expect(document.title).toBe('28 June 2024 at 12:00, Carlina Gallery');
    expect(onstay).not.toHaveBeenCalled();
    await waitFor(() => expect(onstay).toHaveBeenCalledTimes(1));
    expect(onstay.mock.lastCall![0].id).toBe(june[0].id);
    await user.click(screen.getByRole('button', { name: 'Previous photo' }));
    expect(position()).toBe(2);
  });

  it('has no way on at either end', async () => {
    const { user, onstay } = await open(july[0]);
    expect(screen.queryByRole('button', { name: 'Previous photo' })).toBeNull();
    await user.keyboard('{ArrowLeft}');
    expect(position()).toBe(0);
    expect(onstay).not.toHaveBeenCalled();
  });

  it('shows the details, and for the next photo too', async () => {
    const { user } = await open(july[0]);
    const button = screen.getByRole('button', { name: 'Details' });
    await user.click(button);
    const panel = screen.getByRole('complementary', { name: 'Details' });
    expect(panel.textContent).toContain('2024-07-0.jpg');
    await waitFor(() => expect(panel.textContent).toContain('FUJIFILM X-T5'));
    expect(panel.textContent).toContain('Family photos, 2024/Hel');
    expect(panel.textContent).toContain('Set by hand');
    expect(panel.textContent).toContain('Sea');
    await user.keyboard('{ArrowRight}');
    await waitFor(() => expect(server.calls(`GET /api/v1/photos/${encodeURIComponent(july[1].id)}`)).toHaveLength(1));
    await user.click(button);
    expect(screen.queryByRole('complementary')).toBeNull();
  });

  it('leads from the date to the other photos of that time', async () => {
    const { user, onclose } = await open(june[3], { selection: { favourite: 'mine' } });
    const link = async () => {
      if (!document.querySelector('aside')) await user.keyboard('i');
      return screen.getByRole('button', { name: /June 2024 at 12:00$/ });
    };
    expect((await link()).title).toBe('Show in the timeline');
    await user.click(await link());
    expect(goto).toHaveBeenCalledExactlyOnceWith('/', { state: { at: { month: '2024-06', share: 0, photo: june[3].id, below: expect.any(Number) as number } } });
    expect(onclose).not.toHaveBeenCalled();
  });

  it('only closes the photo if all of them are below it, and has no way from the trash', async () => {
    const { user, onclose } = await open(june[3]);
    await user.click(screen.getByRole('button', { name: /June 2024 at 12:00$/ }));
    expect(onclose).toHaveBeenCalledOnce();
    expect(goto).not.toHaveBeenCalled();
    cleanup();
    await open(june[3], { selection: { trashed: true }, sort: 'trashed' });
    expect(screen.getByRole('complementary').textContent).toContain('June 2024 at 12:00');
    expect(screen.queryByRole('button', { name: /June 2024 at 12:00$/ })).toBeNull();
    await user.keyboard('i'); // The next test begins without the details.
  });

  it('goes on to the next photo when this one goes to the trash', async () => {
    const { user, list, onclose } = await open(july[1]);
    server.on('POST /api/v1/photos/changes', { changed: 1, unchanged: 0, refused: [], refused_total: 0, pending: false });
    server.on('GET /api/v1/photos/months', () => new Promise(() => {}));
    await user.keyboard('{Delete}');
    await waitFor(() => expect(list.known(july[1].id)).toBeUndefined());
    expect(server.calls('POST /api/v1/photos/changes')[0].body).toEqual({ photos: [july[1].id], change: { trash: true } });
    expect(position()).toBe(1);
    expect(document.querySelector('[role=status]')!.textContent).toContain('1 photo moved to the trash');
    expect(onclose).not.toHaveBeenCalled();
  });

  it('leaves the keys to what is open above it', async () => {
    const { user, onstay } = await open(july[1]);
    const above = document.body.appendChild(document.createElement('dialog'));
    above.open = true;
    await user.keyboard('{Delete}{ArrowRight}f');
    above.remove();
    expect(server.calls('POST /api/v1/photos/changes')).toEqual([]);
    expect(onstay).not.toHaveBeenCalled();
    await user.keyboard('{ArrowRight}');
    await waitFor(() => expect(onstay).toHaveBeenCalledOnce());
  });

  it('comes back to a photo that was taken out of the trash again, and stays where somebody has gone', async () => {
    const { user, list, onstay } = await open(july[0]);
    let answer = (_: object) => {};
    server.on('POST /api/v1/photos/changes', () => new Promise((resolve) => (answer = resolve)));
    server.on('GET /api/v1/photos/months', () => new Promise(() => {}));
    const done = { changed: 1, unchanged: 0, refused: [], refused_total: 0, pending: false };
    await user.keyboard('{Delete}{ArrowRight}');
    expect(position()).toBe(1);
    answer({ ...done, undo: [{ photos: [july[0].id], change: { restore: true } }] });
    await screen.findByText(/moved to the trash/);
    await waitFor(() => expect(list.known(july[0].id)).toBeUndefined());
    // Without the first photo, the second one is the first.
    expect(position()).toBe(0);
    server.on('POST /api/v1/photos/changes', done);
    server.on('GET /api/v1/photos/months', { months: [summary('2024-07', july), summary('2024-06', june)], undated: { photos: 0, width: 0 } });
    await user.click(screen.getByRole('button', { name: 'Undo' }));
    await waitFor(() => expect(onstay.mock.lastCall![0].id).toBe(july[0].id));
  });

  it('knows that a photo is in the trash also when its address leads there', async () => {
    const thrown = { ...july[0], id: 'thrown', trashed: '2026-12-20T10:00:00Z' };
    server.on('GET /api/v1/photos/thrown', details(thrown));
    const { user } = await open(thrown);
    expect(screen.queryByRole('button', { name: 'Move to the trash' })).toBeNull();
    server.on('POST /api/v1/photos/changes', { changed: 1, unchanged: 0, refused: [], refused_total: 0, pending: false });
    await user.click(screen.getByRole('button', { name: 'Restore' }));
    await waitFor(() => expect(server.calls('POST /api/v1/photos/changes')[0].body).toEqual({ photos: ['thrown'], change: { restore: true } }));
  });

  it('keeps a caption that could not be saved', async () => {
    const { user } = await open(july[0]);
    await user.keyboard('i');
    await user.click(await screen.findByRole('button', { name: 'Add a caption' }));
    await user.type(screen.getByRole('textbox'), 'The pier');
    server.on('POST /api/v1/photos/changes', status(500));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByText('This did not work. Try again.');
    expect(screen.getByRole<HTMLTextAreaElement>('textbox').value).toBe('The pier');
    server.on('POST /api/v1/photos/changes', { changed: 1, unchanged: 0, refused: [], refused_total: 0, pending: false });
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('textbox')).toBeNull());
    await user.keyboard('i'); // The next test begins without the details.
  });

  it('offers another place only to people who see exact ones', async () => {
    const here = { ...library, library_id: july[1].library };
    session.signedIn(signedIn({ memberships: [here] }));
    const { user } = await open(july[1]);
    await user.keyboard('i');
    const place = () => screen.queryByRole('button', { name: 'Change the place', hidden: true });
    await waitFor(() => expect(place()).toBeTruthy());
    session.signedIn(signedIn({ memberships: [{ ...here, location_precision: 'coarse' }] }));
    await waitFor(() => expect(place()).toBeNull());
    expect(screen.getByRole('button', { name: 'Change the date', hidden: true })).toBeTruthy();
  });

  describe('with a face that the gallery has not found', () => {
    const [photo] = july;
    const address = `POST /api/v1/photos/${encodeURIComponent(photo.id)}/faces`;
    const named = (name: string) => screen.findByRole('button', { name, hidden: true });
    const stage = () => document.querySelector('.stage')!;
    /** They may be there already, because the viewer remembers them. */
    const showDetails = async (user: ReturnType<typeof userEvent.setup>) => document.querySelector('aside') ?? user.keyboard('i');

    beforeEach(() => {
      vi.spyOn(Element.prototype, 'clientHeight', 'get').mockReturnValue(600);
      session.config = { ...session.config!, people: true };
      session.signedIn(signedIn({ memberships: [{ ...library, library_id: photo.library }] }));
      server.on('GET /api/v1/people', { people: [{ id: 'anna', library: photo.library, name: 'Anna', photos: 4, unsure: 0, hidden: false }], groups: [], small: 0, hidden: 0, doubts: [] });
      server.on(address, { undo: 'u' });
    });

    it('lets somebody put it into the frame and say who it is', async () => {
      const { user, onclose } = await open(photo);
      await showDetails(user);
      await user.click(await named('Mark somebody'));
      expect(screen.queryByRole('complementary', { hidden: true })).toBeNull();
      const finger = { pointerId: 1, pointerType: 'touch', button: 0, clientX: 300, clientY: 200 };
      await fireEvent.pointerDown(stage(), finger);
      await fireEvent.pointerUp(stage(), finger);
      await user.keyboard('{ArrowRight}');
      await user.click(await named('Who is this?'));
      await user.type(await screen.findByLabelText('Name'), 'anna');
      await user.click(await named('Save'));
      await waitFor(() => expect(server.calls(address)).toHaveLength(1));
      const { area, person } = server.calls(address)[0].body as { area: { x: number; width: number; height: number }; person: string };
      expect(person).toBe('anna');
      // The frame is half as high as the stage, and the photo twice as large as before.
      const whole = Math.min(1000, (600 * photo.width) / photo.height);
      expect(area.width).toBeCloseTo(300 / (2 * whole));
      expect(area.x + area.width / 2).toBeCloseTo((300 - (1000 - whole) / 2) / whole + 20 / (2 * whole));
      await screen.findByRole('complementary', { hidden: true });
      expect(document.querySelector('[role=status]')!.textContent).toContain('Anna is marked in this photo.');
      expect(onclose).not.toHaveBeenCalled();
    });

    it('adds somebody whose face cannot be seen', async () => {
      server.on('POST /api/v1/people/photos', { undo: 'u' });
      const { user } = await open(photo);
      await showDetails(user);
      await user.click(await named('Mark somebody'));
      await user.click(await named('Their face cannot be seen'));
      await user.click(await named('Anna'));
      await waitFor(() => expect(server.calls('POST /api/v1/people/photos')[0]?.body).toEqual({ photos: [photo.id], person: 'anna' }));
      await screen.findByRole('complementary', { hidden: true });
      expect(document.querySelector('[role=status]')!.textContent).toContain('Anna added to 1 photo');
    });

    it('goes back with Escape and with an arrow only once, and says when somebody is there already', async () => {
      server.on(address, status(409, { error: { code: 'somebody_there', message: '' } }));
      const { user, onclose } = await open(photo);
      await showDetails(user);
      await user.click(await named('Mark somebody'));
      expect(stage().querySelector('.next')).toBeNull();
      await user.click(await named('Who is this?'));
      await user.type(await screen.findByLabelText('Name'), 'Ola{Enter}');
      await waitFor(() => expect(document.body.textContent).toContain('already found somebody with a name here'));
      expect(server.calls(address)[0].body).toMatchObject({ name: 'Ola' });
      await fireEvent(document.querySelectorAll('dialog')[1], new Event('close'));
      document.querySelector('dialog')!.dispatchEvent(new Event('cancel', { cancelable: true }));
      await named('Mark somebody');
      expect(onclose).not.toHaveBeenCalled();
      expect(document.querySelector('.frame')).toBeNull();
    });

    it('begins with a part of a very wide photo that can be a face', async () => {
      const wide = { ...photo, width: 6000, height: 600 };
      server.on('GET /api/v1/photos', { photos: [wide], next: null, previous: null });
      server.on('GET /api/v1/photos/months', { months: [summary('2024-07', [wide])], undated: { photos: 0, width: 0 } });
      server.on(`GET /api/v1/photos/${encodeURIComponent(photo.id)}`, details(wide));
      const { user } = await open(wide);
      await showDetails(user);
      await user.click(await named('Mark somebody'));
      await user.click(await named('Who is this?'));
      await user.type(await screen.findByLabelText('Name'), 'Ola{Enter}');
      await waitFor(() => expect(server.calls(address)).toHaveLength(1));
      const { area } = server.calls(address)[0].body as { area: { width: number; height: number } };
      expect(area.height).toBeCloseTo(1);
      expect(area.width * 6000).toBeCloseTo(600);
    });

    it('leaves the next face alone when the one before is saved late, and shows what was taken back', async () => {
      let save!: (answer: object) => void;
      server.on(address, () => new Promise((resolve) => { save = resolve; }));
      server.on('POST /api/v1/people/undo/u', status(204));
      const { user } = await open(photo);
      await showDetails(user);
      await user.click(await named('Mark somebody'));
      await user.click(await named('Who is this?'));
      await user.type(await screen.findByLabelText('Name'), 'Ola{Enter}');
      await waitFor(() => expect(server.calls(address)).toHaveLength(1));
      await fireEvent(document.querySelectorAll('dialog')[1], new Event('close'));
      await user.click(await named('Who is this?'));
      await user.type(await screen.findByLabelText('Name'), 'Ben');
      save({ undo: 'u' });
      await waitFor(() => expect(document.querySelector('[role=status]')!.textContent).toContain('Ola is marked in this photo.'));
      expect(screen.getByLabelText<HTMLInputElement>('Name').value).toBe('Ben');

      server.on(address, { undo: 'u' });
      await user.keyboard('{Enter}');
      await waitFor(() => expect(server.calls(address)).toHaveLength(2));
      expect(server.calls(address)[1].body).toMatchObject({ name: 'Ben' });
      await screen.findByRole('complementary', { hidden: true });
      const path = `GET /api/v1/photos/${encodeURIComponent(photo.id)}`;
      await waitFor(() => expect(document.querySelector('aside')!.textContent).toContain('FUJIFILM X-T5'));
      const before = server.calls(path).length;
      await user.click(await named('Undo'));
      await waitFor(() => expect(server.calls(path).length).toBeGreaterThan(before));
    });

    it('is only for those who may change people, and only while the gallery looks for faces', async () => {
      session.signedIn(signedIn({ memberships: [{ ...library, library_id: photo.library, role: 'viewer' }] }));
      const { user } = await open(photo);
      await showDetails(user);
      await waitFor(() => expect(document.querySelector('aside')!.textContent).toContain('FUJIFILM X-T5'));
      expect(screen.queryByRole('button', { name: 'Mark somebody', hidden: true })).toBeNull();
      session.signedIn(signedIn({ memberships: [{ ...library, library_id: photo.library }] }));
      await named('Mark somebody');
      session.config = { ...session.config!, people: false };
      await waitFor(() => expect(screen.queryByRole('button', { name: 'Mark somebody', hidden: true })).toBeNull());
    });
  });

  it('closes with Escape and says which photo was shown last', async () => {
    const { user, onclose, onstay } = await open(july[0]);
    await user.keyboard('{ArrowRight}');
    document.querySelector('dialog')!.dispatchEvent(new Event('cancel', { cancelable: true }));
    expect(onclose).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ id: july[1].id }));
    await new Promise((resolve) => setTimeout(resolve, 250));
    expect(onstay).not.toHaveBeenCalled();
  });

  it('shows a photo in the middle again to which somebody comes back after swiping', async () => {
    const { user } = await open(july[0]);
    const row = document.querySelector<HTMLElement>('.row')!;
    await swipe(-200, 0, fireEvent.pointerUp);
    await waitFor(() => expect(position()).toBe(1));
    await user.keyboard('{ArrowLeft}');
    expect(position()).toBe(0);
    expect(row.style.translate).toMatch(/^0px( 0px)?$/);
    expect(row.classList.contains('ends')).toBe(false);
  });

  it('closes when somebody pulls the photo down, but not when the browser takes the finger over', async () => {
    const { onclose } = await open(july[0]);
    await swipe(0, 300, fireEvent.pointerCancel);
    const row = document.querySelector<HTMLElement>('.row')!;
    await waitFor(() => expect(row.classList.contains('ends')).toBe(false));
    expect(row.style.translate).toMatch(/^0px( 0px)?$/);
    expect(onclose).not.toHaveBeenCalled();
    await swipe(0, 300, fireEvent.pointerUp);
    expect(onclose).toHaveBeenCalledTimes(1);
  });

  it('shows a photo by its address, also if the months could not be loaded', async () => {
    server.on('GET /api/v1/photos/months', status(503));
    const { list } = await open(july[0]);
    expect(document.title).toBe('28 July 2024 at 12:00, Carlina Gallery');
    // The other photos appear as soon as the months are there.
    server.on('GET /api/v1/photos/months', { months: [summary('2024-07', july), summary('2024-06', june)], undated: { photos: 0, width: 0 } });
    await list.refresh();
    expect(await screen.findByRole('button', { name: 'Next photo' })).toBeTruthy();
  });

  it('goes only one step back when the browser closes the window as well', async () => {
    const { onclose } = await open(july[0]);
    const window = document.querySelector('dialog')!;
    window.dispatchEvent(new Event('cancel'));
    expect(onclose).not.toHaveBeenCalled();
    window.dispatchEvent(new Event('close'));
    window.dispatchEvent(new Event('close'));
    expect(onclose).toHaveBeenCalledOnce();
  });

  it('shows a photo that is not in the list without neighbours, and says when there is none', async () => {
    const other = { ...july[0], id: 'other', taken: '2020-01-01T10:00:00' };
    server.on('GET /api/v1/photos/other', details(other));
    const { list } = await open(other);
    expect(document.title).toBe('1 January 2020 at 10:00, Carlina Gallery');
    expect(document.querySelectorAll('.strip button')).toHaveLength(1);
    document.body.replaceChildren();

    server.on('GET /api/v1/photos/gone', status(404));
    render(Viewer, { list, id: 'gone', onstay: vi.fn(), onclose: vi.fn() });
    expect(await screen.findByRole('heading', { name: 'This photo is not here' })).toBeTruthy();
  });

  it('names the folder itself for a photo that is directly in it', async () => {
    server.on(`GET /api/v1/photos/${encodeURIComponent(july[0].id)}`, { ...details(july[0]), file: { type: 'image/jpeg', size: 1, source: 'Family photos', folder: { id: 'f', path: '' } } });
    const { user } = await open(july[0]);
    if (!screen.queryByRole('complementary')) await user.keyboard('i');
    expect((await screen.findByRole('link', { name: 'Family photos' })).getAttribute('href')).toBe('/folders/f');
  });
});
