import { render, screen, waitFor } from '@testing-library/svelte';
import { expect, it } from 'vitest';
import { fakeServer } from '../../test/fake-server';
import { monthOfPhotos } from '../../test/photos';
import Original from './Original.svelte';

it('lays only pieces of the version over a photo that is on the screen', async () => {
  const photo = { ...monthOfPhotos('2024-07', 1)[0], id: 'p', version: 'one' };
  const prepare = 'POST /api/v1/gallery/assets/p/deep-zoom/prepare';
  const ready = (revision_id: string) => ({ state: 'ready', tiles_total: 4, tiles_ready: 4, revision_id });
  const server = fakeServer({ [prepare]: ready('one') });
  const props = { box: { left: 0, top: 0, width: 4000, height: 3000 }, room: { width: 1000, height: 800 } };
  const page = render(Original, { photo, ...props });
  const pieces = () => page.container.querySelectorAll('img').length;
  await waitFor(() => expect(pieces()).toBeGreaterThan(0));

  // Another heart is no other version.
  await page.rerender({ photo: { ...photo, favourite: true } });
  expect(server.calls(prepare)).toHaveLength(1);

  // The list knows about the new file before the gallery has cut it, or the other way round.
  await page.rerender({ photo: { ...photo, version: 'two' } });
  expect(pieces()).toBe(0);
  expect(await screen.findByText('More detail is not available for this photo.')).toBeTruthy();
  server.on(prepare, ready('three'));
  await page.rerender({ photo: { ...photo, version: 'three' } });
  await waitFor(() => expect(pieces()).toBeGreaterThan(0));
});
