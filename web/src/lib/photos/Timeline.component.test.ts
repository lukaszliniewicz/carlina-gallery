import { page as address } from '$app/state';
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { beforeEach, expect, it, vi } from 'vitest';
import { fakeServer, type RecordedRequest } from '../../test/fake-server';
import { monthOfPhotos, summary } from '../../test/photos';
import { Chosen } from './chosen.svelte';
import { PhotoList } from './list.svelte';
import Timeline from './Timeline.svelte';

beforeEach(() => {
  // There is no layout here, so the wall gets its width from this.
  Object.defineProperty(HTMLElement.prototype, 'clientWidth', { configurable: true, get: () => 1100 });
  vi.stubGlobal('scrollBy', vi.fn());
  return () => delete (HTMLElement.prototype as { clientWidth?: number }).clientWidth;
});

it('finds a photo when all months are there that are laid out together with its own', async () => {
  const [july, june] = [monthOfPhotos('2024-07', 3), monthOfPhotos('2024-06', 5)];
  const { promise, resolve } = Promise.withResolvers<unknown>();
  fakeServer({
    'GET /api/v1/photos/months': { months: [summary('2024-07', july), summary('2024-06', june)], undated: { photos: 0, width: 0 } },
    'GET /api/v1/photos': ({ query }: RecordedRequest) => (query.get('month') === '2024-07' ? { photos: july, next: null, previous: null } : promise),
    'POST /api/v1/previews/requests': { photos: [] }
  });
  const list = new PhotoList({});
  await list.refresh();
  list.wantMonths(['2024-07']); // The opened photo needs only this one.
  await waitFor(() => expect(list.around(july[1].id, 0)).toBeTruthy());
  const page = render(Timeline, { list, chosen: new Chosen(list), hrefOf: ({ id }) => `/photo/${id}`, onopen: vi.fn() });
  await page.component.reveal(july[1].id);
  expect(screen.queryByRole('link')).toBeNull();
  resolve({ photos: june, next: null, previous: null });
  await waitFor(() => expect((document.activeElement as HTMLElement).dataset.photo).toBe(july[1].id));
});

it('opens at the photo for which somebody came, and lets it stand out until they go on', async () => {
  const [july, june] = [monthOfPhotos('2024-07', 3), monthOfPhotos('2024-06', 5)];
  fakeServer({
    'GET /api/v1/photos/months': { months: [summary('2024-07', july), summary('2024-06', june)], undated: { photos: 0, width: 0 } },
    'GET /api/v1/photos': ({ query }: RecordedRequest) => ({ photos: query.get('month') === '2024-07' ? july : june, next: null, previous: null }),
    'POST /api/v1/previews/requests': { photos: [] }
  });
  address.state = { at: { month: '2024-06', share: 0, photo: june[2].id, below: -200 } };
  const list = new PhotoList({});
  await list.refresh();
  render(Timeline, { list, chosen: new Chosen(list), hrefOf: ({ id }) => `/photo/${id}`, onopen: vi.fn() });
  address.state = {};
  await waitFor(() => expect((document.activeElement as HTMLElement).dataset.photo).toBe(june[2].id));
  const sought = () => [...document.querySelectorAll<HTMLElement>('.sought [data-photo]')].map(({ dataset }) => dataset.photo);
  expect(sought()).toEqual([june[2].id]);
  /** The wall begins here on the page, which has been scrolled this far. */
  const lies = async (begins: number, scrolled: number) => {
    vi.stubGlobal('scrollY', scrolled);
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockReturnValue({ top: begins - scrolled, left: 0, width: 100, height: 100 } as DOMRect);
    await fireEvent.scroll(window);
  };
  await lies(0, 0);
  vi.mocked(window.scrollBy).mockClear();
  // Something appears above the photos, and that is nobody who scrolls.
  await lies(198, 0);
  expect(window.scrollBy).not.toHaveBeenCalled();
  expect(sought()).toEqual([june[2].id]);
  await lies(198, 900);
  await waitFor(() => expect(sought()).toEqual([]));
  // Further down, the photos stay where they are on the screen.
  await lies(60, 900);
  expect(window.scrollBy).toHaveBeenCalledExactlyOnceWith({ top: -138, behavior: 'instant' });
});
