import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import AlbumsView from './AlbumsView.svelte';
import { fakeServer } from '../test/fake-server';
import { library, uuid } from '../test/fixtures';

const album = {
  id: uuid(200),
  library_id: library.library_id,
  name: 'Summer',
  generation: 1,
  head_revision_id: uuid(201),
  next_ordinal: 1,
  created_at: '2026-08-04T12:00:00Z'
};
const albums = `/api/v1/libraries/${library.library_id}/albums`;

describe('albums', () => {
  it('creates an album and opens it', async () => {
    let created = false;
    const status = { album, library_generation: 1, history: [] };
    const server = fakeServer({
      [`GET ${albums}`]: () => ({ albums: created ? [album] : [], library_generation: 1 }),
      [`POST ${albums}/commands`]: () => {
        created = true;
        return status;
      },
      [`GET /api/v1/albums/${album.id}`]: status,
      [`GET /api/v1/albums/${album.id}/items`]: { album, items: [] }
    });
    const user = userEvent.setup();
    render(AlbumsView, { memberships: [library], albumWriteLibraryIDs: [library.library_id], csrfToken: 'test-csrf-token' });
    await screen.findByText('No albums in this library yet.');

    await user.click(screen.getByRole('button', { name: 'New album' }));
    await user.type(screen.getByRole('textbox', { name: 'New album name' }), 'Summer');
    await user.click(screen.getByRole('button', { name: 'Create' }));

    expect(await screen.findByRole('heading', { name: 'Summer' })).toBeTruthy();
    expect(await screen.findByText('This album has no visible photographs yet.')).toBeTruthy();
    expect(server.calls(`POST ${albums}/commands`)[0].body).toMatchObject({ operation: 'create', name: 'Summer' });
  });

  it('offers no new album to someone who may only look', async () => {
    fakeServer({ [`GET ${albums}`]: { albums: [], library_generation: 1 } });

    render(AlbumsView, { memberships: [{ ...library, role: 'viewer' }], albumWriteLibraryIDs: [] });

    await screen.findByText('No albums in this library yet.');
    expect(screen.queryByRole('button', { name: 'New album' })).toBeNull();
  });
});
