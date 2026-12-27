import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import SmartAlbumsView from './SmartAlbumsView.svelte';
import { fakeServer } from '../test/fake-server';
import { library, photo, viewerRoutes, uuid } from '../test/fixtures';

const album = {
  id: uuid(300),
  library_id: library.library_id,
  name: 'Walks',
  generation: 1,
  head_revision_id: uuid(301),
  created_at: '2026-08-04T12:00:00Z',
  expression: { filename_terms: ['walk'], sort: 'capture_newest' }
};
const photos = [photo(1, 'walk-1.jpg'), photo(2, 'walk-2.jpg')];
const path = `/api/v1/smart-albums/${album.id}`;
const trash = `/api/v1/gallery/assets/${photos[1].asset_id}/source-mutation`;
const lifecycle = {
  asset_id: photos[1].asset_id,
  current_revision_id: photos[1].revision_id,
  library_id: library.library_id,
  generation: 1,
  lifecycle_state: 'active',
  editable: true,
  allowed_operations: ['trash'],
  history: []
};

/** Opens the album and loads both of its pages. */
async function show() {
  const server = fakeServer({
    [`GET /api/v1/libraries/${library.library_id}/smart-albums`]: { albums: [album], library_generation: 1 },
    [`GET ${path}`]: { album, library_generation: 1, history: [] },
    [`GET ${path}/items`]: ({ query }: { query: URLSearchParams }) =>
      query.get('cursor') ? { album, items: [photos[1]] } : { album, items: [photos[0]], next_cursor: 'page-2' },
    ...viewerRoutes(photos[1]),
    [`GET ${trash}`]: lifecycle,
    [`POST ${trash}/commands`]: { ...lifecycle, generation: 2, lifecycle_state: 'trashed', allowed_operations: ['restore'] }
  });
  const user = userEvent.setup();
  render(SmartAlbumsView, {
    libraryID: library.library_id,
    memberships: [library],
    csrfToken: 'test-csrf-token',
    enabled: true,
    sourceMutationEnabled: true,
    reviewPregenerationEnabled: false
  });
  await user.click(await screen.findByRole('button', { name: /Walks/ }));
  await screen.findByRole('button', { name: 'Open walk-1.jpg' });
  await user.click(screen.getByRole('button', { name: /Load more/ }));
  await user.click(await screen.findByRole('button', { name: 'Open walk-2.jpg' }));
  const viewer = within(screen.getByRole('dialog', { name: 'walk-2.jpg' }));
  return { server, user, viewer, items: () => server.calls(`GET ${path}/items`).length };
}

describe('photos in a smart album', () => {
  it('stay as they are after looking at one', async () => {
    const { server, user, viewer } = await show();
    const before = server.requests.filter((r) => r.method === 'GET').length;

    await user.click(viewer.getByRole('button', { name: 'Close review workspace' }));

    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(server.requests.filter((r) => r.method === 'GET')).toHaveLength(before);
    expect(screen.getByRole('button', { name: 'Open walk-2.jpg' })).toBeTruthy();
  });

  it('are all fetched again after a change which affects the album', async () => {
    const { user, viewer, items } = await show();
    await user.click(viewer.getByRole('button', { name: 'Photo details' }));
    await user.click(await viewer.findByRole('button', { name: 'Move to trash' }));
    await user.click(viewer.getByRole('button', { name: 'Confirm move to trash' }));
    await viewer.findByText('In trash');
    await user.click(viewer.getByRole('button', { name: 'Close review workspace' }));

    // Two pages were on screen, so both are asked for again.
    await waitFor(() => expect(items()).toBe(4));
    expect(await screen.findByRole('button', { name: 'Open walk-2.jpg' })).toBeTruthy();
  });
});
