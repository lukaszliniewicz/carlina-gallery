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
    fakeServer({ 'GET /api/v1/photos': { photos, next: null, unprepared: 1204 }, 'GET /api/v1/photos/looks': { models: [] }, 'POST /api/v1/previews/requests': { photos: [] } });
    render(Photos, { question: questionIn('?meaning=boats'), within: '?meaning=boats', search: true });
    expect(await screen.findByText(/^1,204 photos are not ready for this kind of search yet/)).toBeTruthy();
    const links = screen.getAllByRole('link', { name: /^Photo/ });
    expect(links).toHaveLength(3);
    // They are not in the order of days, so no key can be for one.
    links[0].focus();
    await userEvent.keyboard('{Shift>}X{/Shift}');
    expect(screen.queryByRole('toolbar')).toBeNull();
  });

  describe('a second look at what fits best', () => {
    const looks = '/api/v1/photos/looks';
    const home = { key: 'home', name: 'd1-2b', loading_seconds: 4, levels: [{ photos: 20, seconds: 5 }, { photos: 150, seconds: 40 }], fits: 0.7 };
    const other = { ...home, key: 'other', name: 'd3-mini', loading_seconds: 0, levels: [{ photos: 50, seconds: 40 }] };
    /** The photos on the page, from the first one on. */
    const order = () => screen.getAllByRole('link', { name: /^Photo/ }).map((link) => Number(link.getAttribute('href')!.split(/[/?]/)[3]));

    async function found(models: unknown[] = [home], photos = monthOfPhotos('2024-07', 30), answer: unknown = { photos, next: null }, more = '') {
      let say!: (...said: unknown[]) => void;
      let end!: () => void;
      const server = fakeServer({
        'GET /api/v1/photos': answer, 'POST /api/v1/previews/requests': { photos: [] }, [`GET ${looks}`]: { models },
        [`POST ${looks}`]: () => new Response(new ReadableStream({
          start(controller) {
            say = (...said) => said.forEach((one) => controller.enqueue(new TextEncoder().encode(`${JSON.stringify(one)}\n`)));
            end = () => controller.close();
          }
        }), { headers: { 'Content-Type': 'application/x-ndjson' } })
      });
      const page = (more: string) => ({ question: questionIn(`?meaning=boats${more}`), within: `?meaning=boats${more}` });
      const { rerender } = render(Photos, { ...page(more), search: true });
      await screen.findAllByRole('link', { name: /^Photo/ });
      const at = (more: string) => rerender(page(more));
      const by = (wanted: string) => at(`&order=${wanted}`);
      const likely = (index: number, number: number) => ({ photo: photos[index].id, version: photos[index].version, likely: number });
      return { server, at, by, likely, say: (...said: unknown[]) => say(...said), end: () => end() };
    }

    it('puts the photos in another order, and back again', async () => {
      const { server, likely, say, end } = await found();
      await userEvent.click(await screen.findByRole('button', { name: 'Best 20, 5 seconds' }));
      expect(screen.getByText('d1-2b is starting, which can take 4 seconds.')).toBeTruthy();
      expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Stop' }));
      expect(server.calls(`POST ${looks}`)[0].body).toMatchObject({ selection: { meaning: 'boats' }, model: 'home', photos: 20 });
      say({ model: 'd1-2b', photos: 20 }, {}, likely(0, 0.1), likely(1, 0.3));
      expect(await screen.findByText('d1-2b has looked at 2 of 20 photos.')).toBeTruthy();
      expect(order().slice(0, 4)).toEqual([0, 1, 2, 3]);
      say(likely(2, 0.9), { looked: 3, left_out: 1 });
      end();
      expect(await screen.findByText('d1-2b has looked at 3 photos and put them in this order. One photo kept its place, because the model may not have it or cannot read it.')).toBeTruthy();
      expect(order().slice(0, 4)).toEqual([2, 1, 0, 3]);
      const back = screen.getByRole('button', { name: 'Show the first order' });
      expect(document.activeElement).toBe(back);
      // All 30 are the next level, because there are no more.
      expect(screen.getByRole('button', { name: 'All 30, 8 seconds' })).toBeTruthy();
      await userEvent.click(back);
      expect(order().slice(0, 4)).toEqual([0, 1, 2, 3]);
      await userEvent.click(screen.getByRole('button', { name: 'Show the new order' }));
      expect(order().slice(0, 4)).toEqual([2, 1, 0, 3]);
    });

    it('waits with the new order for somebody who is at the photos', async () => {
      const { likely, say, end } = await found();
      await userEvent.click(await screen.findByRole('button', { name: /^Best 20/ }));
      screen.getAllByRole('link', { name: /^Photo/ })[5].focus();
      say({ model: 'd1-2b', photos: 20 }, likely(0, 0.1), likely(3, 0.9), { looked: 2, left_out: 0 });
      end();
      await userEvent.click(await screen.findByRole('button', { name: 'Show the new order' }));
      expect(order()[0]).toBe(3);
    });

    it('stops when somebody wants that, and keeps the order', async () => {
      const { likely, say, end } = await found([home, other]);
      await userEvent.selectOptions(await screen.findByRole('combobox', { name: 'with' }), 'd3-mini');
      await userEvent.click(screen.getByRole('button', { name: 'All 30, 25 seconds' }));
      say({ model: 'd3-mini', photos: 30 }, likely(4, 0.9));
      expect(await screen.findByText('d3-mini has looked at 1 of 30 photos.')).toBeTruthy();
      await userEvent.click(screen.getByRole('button', { name: 'Stop' }));
      expect(await screen.findByText(/^d3-mini can look at the best ones more closely/)).toBeTruthy();
      // What still comes then does not count.
      say({ looked: 1, left_out: 0 });
      end();
      await new Promise((resolve) => { setTimeout(resolve, 20); });
      expect(screen.queryByRole('button', { name: 'Show the new order' })).toBeNull();
      expect(order()[0]).toBe(0);
    });

    it.each([
      { what: 'a model that does not answer', said: [{ model: 'd1-2b', photos: 20 }, { looked: 0, left_out: 1, problem: 'second_look_no_answer' }], text: /^d1-2b does not answer/ },
      { what: 'an answer that breaks off', said: [{ model: 'd1-2b', photos: 20 }], text: /^That did not work/ }
    ])('says what is wrong with $what', async ({ said, text }) => {
      const { say, end } = await found();
      await userEvent.click(await screen.findByRole('button', { name: /^Best 20/ }));
      say(...said);
      end();
      expect((await screen.findAllByText(text)).length).toBeGreaterThan(0);
      expect(order()[0]).toBe(0);
      expect(document.activeElement).toBe(screen.getByRole('button', { name: /^Best 20/ }));
    });

    it('keeps the places of photos that the model has not seen', async () => {
      const { likely, say, end } = await found();
      await userEvent.click(await screen.findByRole('button', { name: /^Best 20/ }));
      say({ model: 'd1-2b', photos: 20 }, likely(0, 0.1), likely(2, 0.3), likely(3, 0.9), { looked: 3, left_out: 17 });
      end();
      await screen.findByRole('button', { name: 'Show the first order' });
      expect(order().slice(0, 5)).toEqual([3, 1, 2, 0, 4]);
    });

    it('says which order is there when a longer look comes to somebody at the photos', async () => {
      const { likely, say, end } = await found();
      await userEvent.click(await screen.findByRole('button', { name: /^Best 20/ }));
      say({ model: 'd1-2b', photos: 20 }, likely(2, 0.9), likely(0, 0.1), { looked: 2, left_out: 0 });
      end();
      await screen.findByRole('button', { name: 'Show the first order' });
      await userEvent.click(screen.getByRole('button', { name: /^All 30/ }));
      screen.getAllByRole('link', { name: /^Photo/ })[5].focus();
      say({ model: 'd1-2b', photos: 30 }, likely(4, 0.9), likely(0, 0.1), { looked: 2, left_out: 0 });
      end();
      const fresh = await screen.findByRole('button', { name: 'Show the new order' });
      expect(order()[0]).toBe(2);
      expect(screen.getByRole('button', { name: 'Show the first order' })).toBeTruthy();
      await userEvent.click(fresh);
      expect(order()[0]).toBe(4);
      await userEvent.click(screen.getByRole('button', { name: 'Show the first order' }));
      expect(order()[0]).toBe(0);
    });

    it('knows two computers with the same model apart', async () => {
      const { likely, say, end } = await found([home, { ...home, key: 'attic' }]);
      await userEvent.click(await screen.findByRole('button', { name: /^Best 20/ }));
      say({ model: 'd1-2b', photos: 20 }, ...Array.from({ length: 20 }, (_, index) => likely(index, 0.5)), { looked: 20, left_out: 0 });
      end();
      await screen.findByRole('button', { name: 'Show the first order' });
      expect(screen.queryByRole('button', { name: /^Best 20/ })).toBeNull();
      await userEvent.selectOptions(screen.getByRole('combobox', { name: 'with' }), 'attic');
      expect(screen.getByRole('button', { name: /^Best 20/ })).toBeTruthy();
    });

    it('shows by date only what fits, in the eyes of the model that has looked', async () => {
      // The best one is the oldest, and one has no date.
      const [june] = monthOfPhotos('2024-06', 1);
      const july = monthOfPhotos('2024-07', 3).map((photo, index) => ({ ...photo, taken: `2024-07-${20 - index}T12:00:00` }));
      const photos = [june, july[2], { ...monthOfPhotos('2023-01', 1)[0], taken: null }, july[0], july[1]];
      const good = photos.slice(0, 4);
      const asked = (query: URLSearchParams) => JSON.parse(query.get('selection')!) as { good?: boolean };
      const { server, by, likely, say, end } = await found([home], photos, ({ query }: { query: URLSearchParams }) => ({ photos: asked(query).good ? good : photos, next: null }));
      const shown = () => [...document.querySelectorAll('.timeline a[href]')].map((link) => link.getAttribute('href')!);
      const at = (photo: { id: string }, wanted: string) => `/photo/${photo.id}?meaning=boats&order=${wanted}`;
      await by('newest');
      expect(await screen.findByText('By date you see only the photos that fit best.')).toBeTruthy();
      expect(shown()).toEqual([july[0], july[2], june, photos[2]].map((photo) => at(photo, 'newest')));
      expect(screen.getByRole('heading', { level: 2, name: /June 2024/ })).toBeTruthy();
      expect(server.calls('GET /api/v1/photos').map(({ query }) => asked(query))).toEqual([{ meaning: 'boats', best: 500 }, { meaning: 'boats', good: true }]);
      expect(server.calls('GET /api/v1/photos/months')).toHaveLength(0);
      await by('oldest');
      await expect.poll(shown).toEqual([june, july[2], july[0], photos[2]].map((photo) => at(photo, 'oldest')));

      await by('best');
      await userEvent.click(await screen.findByRole('button', { name: /^All 5/ }));
      say({ model: 'd1-2b', photos: 5 }, likely(0, 0.2), likely(1, 0.8), likely(2, 0.6), likely(3, 0.7), likely(4, 0.9), { looked: 5, left_out: 0 });
      end();
      await screen.findByRole('button', { name: 'Show the first order' });
      await by('newest');
      expect(await screen.findByText('By date you see only the photos that d1-2b finds fitting.')).toBeTruthy();
      await expect.poll(shown).toEqual(july.map((photo) => at(photo, 'newest')));
      expect(screen.queryByRole('button', { name: /^All 5/ })).toBeNull();
      await by('best');
      // What the model has said is still there.
      expect(await screen.findByRole('button', { name: 'Show the first order' })).toBeTruthy();
      await expect.poll(() => shown()[0]).toContain(july[1].id);
    });

    it('says so if nothing fits by date, and leads back', async () => {
      const { by, likely, say, end } = await found([home], monthOfPhotos('2024-07', 2));
      await userEvent.click(await screen.findByRole('button', { name: /^All 2/ }));
      say({ model: 'd1-2b', photos: 2 }, likely(0, 0.2), likely(1, 0.1), { looked: 2, left_out: 0 });
      end();
      await screen.findByRole('button', { name: 'Show the first order' });
      await by('newest');
      expect(await screen.findByRole('heading', { name: 'None of these photos fits well enough' })).toBeTruthy();
      expect(screen.getByText(/^d1-2b has looked at the best ones/)).toBeTruthy();
      await by('best');
      await expect.poll(() => document.querySelectorAll('.timeline a[href]').length).toBe(2);
      expect(screen.queryByRole('heading', { name: 'None of these photos fits well enough' })).toBeNull();
    });

    it('looks again by itself if the address asks for it', async () => {
      const { server, likely, say, end, at } = await found([home, other], undefined, undefined, '&look=50&with=other');
      await expect.poll(() => server.calls(`POST ${looks}`).map(({ body }) => body)).toEqual([{ selection: { meaning: 'boats', best: 500 }, model: 'other', photos: 50 }]);
      // Nobody has pressed anything, so the keyboard stays where it is.
      expect(document.activeElement).toBe(document.body);
      say({ model: 'd3-mini', photos: 30 }, likely(0, 0.1), likely(3, 0.9), { looked: 2, left_out: 0 });
      end();
      await screen.findByRole('button', { name: 'Show the first order' });
      expect(order()[0]).toBe(3);
      await at('&look=50&with=other&order=newest');
      await at('&look=50&with=other');
      // Going to the order of time and back needs no other look, but another number of photos does.
      expect(server.calls(`POST ${looks}`)).toHaveLength(1);
      await at('&look=100');
      await expect.poll(() => server.calls(`POST ${looks}`)).toHaveLength(2);
      expect(server.calls(`POST ${looks}`)[1].body).toMatchObject({ model: 'home', photos: 100 });
    });

    it('offers nothing without a model', async () => {
      const { server } = await found([]);
      await expect.poll(() => server.calls(`GET ${looks}`).length).toBe(1);
      expect(screen.queryByText(/more closely/)).toBeNull();
    });
  });

  it('leads from an empty gallery to the folders', async () => {
    fakeServer({ 'GET /api/v1/photos/months': nothing });
    render(Photos);
    expect(await screen.findByRole('heading', { name: 'There are no photos yet' })).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Add a folder with photos' }).getAttribute('href')).toBe('/setup');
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
