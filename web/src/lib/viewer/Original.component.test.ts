import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { beforeEach, expect, it, vi } from 'vitest';
import { fakeServer } from '../../test/fake-server';
import { monthOfPhotos } from '../../test/photos';
import type { Photo } from '../photos/api';
import { previewStore, type Previews } from '../previews.svelte';
import Original from './Original.svelte';

const requests = 'POST /api/v1/previews/requests';
const itself = '/api/v1/gallery/assets/p/original?version=one';
const photo = (more: Partial<Photo>): Photo => ({ ...monthOfPhotos('2024-07', 1)[0], id: 'p', version: 'one', name: 'a.jpg', width: 6000, height: 4000, ...more });
const picture = () => document.querySelector('img');
const address = () => picture()?.getAttribute('src');
let server: ReturnType<typeof fakeServer>;

/** The browser has a picture with this many pixels. */
async function loaded(width = 6000, height = 4000) {
  vi.spyOn(picture()!, 'naturalWidth', 'get').mockReturnValue(width);
  vi.spyOn(picture()!, 'naturalHeight', 'get').mockReturnValue(height);
  await fireEvent.load(picture()!);
}

function serverMakes(version: string, previews: Previews) {
  server.on(requests, { photos: [{ asset_id: 'p', revision_id: version, previews }] });
}

beforeEach(() => {
  server = fakeServer();
  previewStore.signedIn('');
  previewStore.signedIn('token');
});

it('shows the original itself and has nothing made', async () => {
  const page = render(Original, { photo: photo({}), needed: false });
  expect(address()).toBe(itself);
  expect(screen.queryByRole('status')).toBeNull();
  await page.rerender({ needed: true });
  expect(screen.getByRole('status').textContent).toBe('Loading every detail…');
  await loaded();
  expect(screen.queryByRole('status')).toBeNull();

  // Another heart is no other version.
  const before = picture();
  await page.rerender({ photo: photo({ favourite: true }) });
  expect(picture()).toBe(before);
  await page.rerender({ photo: photo({ version: 'two' }) });
  expect(picture()).not.toBe(before);
  expect(screen.getByRole('status')).toBeTruthy();
  expect(server.calls(requests)).toHaveLength(0);
});

it.each([
  ['the browser cannot show it', photo({ name: 'a.NEF' })],
  ['it has too many pixels for a phone', photo({ width: 12000, height: 9000 })]
])('has a picture made if %s', async (_, photo) => {
  serverMakes('one', { full: { id: 'made', width: 6000, height: 4000 } });
  render(Original, { photo, needed: true });
  expect(picture()).toBeNull();
  await waitFor(() => expect(address()).toBe('/api/v1/previews/made'));
  expect(server.calls(requests)[0].body).toEqual({ asset_ids: ['p'], large: true, full: true, next: false });
  await loaded();
  expect(screen.queryByRole('status')).toBeNull();
});

it.each([
  ['the server refuses the original', () => fireEvent.error(picture()!)],
  ['the file is another one by now', () => loaded(3000, 4000)]
])('has a picture made if %s', async (_, happens) => {
  serverMakes('one', { full: { id: 'made', width: 6000, height: 4000 } });
  render(Original, { photo: photo({}), needed: true });
  await happens();
  await waitFor(() => expect(address()).toBe('/api/v1/previews/made'));
});

it('says so if there is nothing more to see', async () => {
  serverMakes('one', { failed: true });
  render(Original, { photo: photo({ name: 'a.nef' }), needed: true });
  expect(await screen.findByText('More detail is not available for this photo.')).toBeTruthy();
});
