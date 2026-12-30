import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { appRoutes, session as signedIn } from '../../test/fixtures';
import { monthOfPhotos, summary } from '../../test/photos';
import type { PublicConfig } from '../auth';
import { session } from '../session.svelte';
import Photos from './Photos.svelte';
import { questionIn } from './question';

const nothing = { months: [], undated: { photos: 0, width: 0 } };

beforeEach(() => {
  session.config = { ...(appRoutes()['GET /api/v1/config/public'] as PublicConfig), source_management_enabled: true };
  session.signedIn(signedIn());
  // There is no layout here, so the wall gets its width from this.
  Object.defineProperty(HTMLElement.prototype, 'clientWidth', { configurable: true, get: () => 1100 });
  return () => delete (HTMLElement.prototype as { clientWidth?: number }).clientWidth;
});

describe('page with photos', () => {
  it('shows the photos of the newest month under their days', async () => {
    const photos = monthOfPhotos('2024-07', 10);
    photos[0] = { ...photos[0], place: 'Hel', favourite: true, previews: { failed: true } };
    fakeServer({
      'GET /api/v1/photos/months': { months: [summary('2024-07', photos)], undated: { photos: 0, width: 0 } },
      'GET /api/v1/photos': { photos, next: null, previous: null },
      'POST /api/v1/previews/requests': { photos: [] }
    });
    render(Photos);
    const first = await screen.findByRole('link', { name: 'Photo, 28 July 2024 at 12:00, Hel' });
    expect(first.getAttribute('href')).toBe('/photo/2024-07/0');
    expect(first.textContent).toBe('2024-07-0.jpg');
    expect(screen.getAllByRole('link', { name: /^Photo/ })).toHaveLength(10);
    expect(screen.getByRole('heading', { level: 1 }).textContent).toBe('July 2024');
    expect(screen.getByRole('heading', { level: 2, name: /^Sunday,? 28 July 2024/ }).textContent).toContain('Hel');
  });

  it('has one stop for the keyboard, and chooses a whole day with one key', async () => {
    const photos = monthOfPhotos('2024-07', 10);
    fakeServer({
      'GET /api/v1/photos/months': { months: [summary('2024-07', photos)], undated: { photos: 0, width: 0 } },
      'GET /api/v1/photos': { photos, next: null, previous: null },
      'POST /api/v1/previews/requests': { photos: [] }
    });
    render(Photos);
    const links = await screen.findAllByRole('link', { name: /^Photo/ });
    const stops = () => links.filter(({ tabIndex }) => tabIndex === 0);
    expect(stops()).toEqual([links[0]]);
    links[3].focus();
    await userEvent.keyboard('{Shift>}X{/Shift}');
    expect(stops()).toEqual([links[3]]);
    const day = photos.filter(({ taken }) => taken?.slice(0, 10) === photos[3].taken?.slice(0, 10));
    expect(screen.getByRole('toolbar').textContent).toContain(`${day.length} photo`);
    await userEvent.keyboard('{Escape}');
    expect(screen.queryByRole('toolbar')).toBeNull();
  });

  it.each([
    { knows: 'what photos show', suggestions: [{ kind: 'meaning', label: 'old car', condition: { meaning: 'old car' } }], href: '/?is=raw&meaning=old+car' },
    { knows: 'only words', suggestions: [], href: undefined },
    { knows: 'what photos show, for two of them', more: '&words=boat', suggestions: [{ kind: 'meaning', label: 'old car', condition: { meaning: 'old car' } }], href: undefined }
  ])('leads on from words that are nowhere, in a gallery that knows $knows', async ({ suggestions, href, more = '' }) => {
    fakeServer({ 'GET /api/v1/photos/months': nothing, 'GET /api/v1/photos/suggestions': { suggestions } });
    const within = `?is=raw&words=old+car${more}`;
    render(Photos, { question: questionIn(within), within, search: true });
    expect(await screen.findByText(href ? /^The gallery has looked for “old car” in names/ : 'Take one of the labels away to see more.')).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Photos that show “old car”' })?.getAttribute('href')).toBe(href);
  });

  it('says what search by meaning does not know yet', async () => {
    const photos = monthOfPhotos('2024-07', 3);
    fakeServer({ 'GET /api/v1/photos': { photos, next: null, unprepared: 1204 }, 'POST /api/v1/previews/requests': { photos: [] } });
    render(Photos, { question: questionIn('?meaning=boats'), within: '?meaning=boats', search: true });
    expect(await screen.findByText(/^1,204 photos are not ready for this kind of search yet/)).toBeTruthy();
    const links = screen.getAllByRole('link', { name: /^Photo/ });
    expect(links).toHaveLength(3);
    // They are not in the order of days, so no key can be for one.
    links[0].focus();
    await userEvent.keyboard('{Shift>}X{/Shift}');
    expect(screen.queryByRole('toolbar')).toBeNull();
  });

  it('leads from an empty gallery to the folders', async () => {
    fakeServer({ 'GET /api/v1/photos/months': nothing });
    render(Photos);
    expect(await screen.findByRole('heading', { name: 'There are no photos yet' })).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Add a folder with photos' }).getAttribute('href')).toBe('/settings/folders?first');
  });

  it('explains an empty page of favourites, and a server that does not answer', async () => {
    const server = fakeServer({ 'GET /api/v1/photos/months': nothing });
    const page = render(Photos, { question: { selection: { favourite: 'mine' } }, title: 'Favourites', none: 'No favourites yet' });
    expect(await screen.findByRole('heading', { name: 'No favourites yet' })).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Add a folder with photos' })).toBeNull();
    page.unmount();
    server.on('GET /api/v1/photos/months', status(503));
    render(Photos);
    expect((await screen.findByRole('alert')).textContent).toBe('The photos could not be loaded. The gallery tries again by itself.');
  });
});
