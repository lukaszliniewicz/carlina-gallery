import { render, screen, waitFor } from '@testing-library/svelte';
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
