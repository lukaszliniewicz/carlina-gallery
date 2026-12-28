import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import App from '../test/App.svelte';
import { fakeServer } from '../test/fake-server';
import { appRoutes, photo, timeline, uuid, viewerRoutes } from '../test/fixtures';

const first = photo(1, 'meadow.jpg');
const second = photo(2, 'harbour.jpg');
const photos = [first, second];

function open(options: Parameters<typeof appRoutes>[0] = {}, extra: Record<string, unknown> = {}) {
  const server = fakeServer({ ...appRoutes({ photos, ...options }), ...viewerRoutes(first), ...extra });
  const user = userEvent.setup();
  render(App);
  return { server, user };
}

const card = (name: string) => screen.findByRole('button', { name: `Open ${name}` });
const nav = () => within(screen.getByRole('complementary', { name: 'Primary navigation' }));

/** Opens the first photo and its details panel. */
async function openDetails(user: ReturnType<typeof userEvent.setup>) {
  await user.click(await card('meadow.jpg'));
  const viewer = within(screen.getByRole('dialog', { name: 'meadow.jpg' }));
  await user.click(viewer.getByRole('button', { name: 'Photo details' }));
  return viewer;
}

describe('looking at photos', () => {
  it('opens a photo and closes it with Escape, returning to its card', async () => {
    const { user } = open();
    const opener = await card('meadow.jpg');

    await user.click(opener);
    expect(screen.getByRole('dialog', { name: 'meadow.jpg' })).toBeTruthy();
    await user.keyboard('{Escape}');

    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(opener));
  });

  it('marks a photo as a favourite', async () => {
    const preference = {
      asset_id: first.asset_id,
      current_revision_id: first.revision_id,
      library_id: first.library_id,
      generation: 0,
      preference_revision_id: null,
      favorite: false,
      rating: null,
      history: []
    };
    const path = `/api/v1/gallery/assets/${first.asset_id}/preferences`;
    const { server, user } = open(
      { config: { preferences_enabled: true } },
      {
        [`GET ${path}`]: preference,
        [`POST ${path}/commands`]: { ...preference, generation: 1, preference_revision_id: uuid(9), favorite: true }
      }
    );
    const viewer = await openDetails(user);

    await user.click(await viewer.findByRole('button', { name: '☆ Favourite' }));

    expect(await viewer.findByRole('button', { name: '★ Favourite', pressed: true })).toBeTruthy();
    expect(server.calls(`POST ${path}/commands`)[0].body).toMatchObject({ operation: 'set', favorite: true });
  });

  it('asks before moving a photo to trash, and Cancel changes nothing', async () => {
    const path = `/api/v1/gallery/assets/${first.asset_id}/source-mutation`;
    const lifecycle = {
      asset_id: first.asset_id,
      current_revision_id: first.revision_id,
      library_id: first.library_id,
      generation: 1,
      lifecycle_state: 'active',
      editable: true,
      allowed_operations: ['trash'],
      history: []
    };
    const { server, user } = open(
      { config: { source_mutation_enabled: true } },
      {
        [`GET ${path}`]: lifecycle,
        [`POST ${path}/commands`]: { ...lifecycle, generation: 2, lifecycle_state: 'trashed', allowed_operations: ['restore'] }
      }
    );
    const viewer = await openDetails(user);

    await user.click(await viewer.findByRole('button', { name: 'Move to trash' }));
    expect(viewer.getByText('Move this photo to trash?')).toBeTruthy();
    await user.click(viewer.getByRole('button', { name: 'Cancel' }));
    expect(viewer.queryByText('Move this photo to trash?')).toBeNull();
    expect(server.calls(`POST ${path}/commands`)).toEqual([]);

    await user.click(viewer.getByRole('button', { name: 'Move to trash' }));
    await user.click(viewer.getByRole('button', { name: 'Confirm move to trash' }));
    await waitFor(() => expect(server.calls(`POST ${path}/commands`)).toHaveLength(1));
    expect(server.calls(`POST ${path}/commands`)[0].body).toMatchObject({ operation: 'trash' });
    expect(server.calls(`POST ${path}/commands`)[0].headers.get('X-CSRF-Token')).toBe('test-csrf-token');
  });
});

describe('moving between sections', () => {
  const lastSelection = (server: ReturnType<typeof fakeServer>) =>
    server.calls('GET /api/v1/photos').at(-1)!.query.get('selection');

  it('shows the whole timeline again after Favourites', async () => {
    const { server, user } = open({ config: { preferences_enabled: true } });
    await card('meadow.jpg');

    await user.click(nav().getByRole('button', { name: 'Favourites' }));
    expect(await screen.findByRole('heading', { name: 'Favourites' })).toBeTruthy();
    await waitFor(() => expect(lastSelection(server)).toContain('{"favourite":"mine"}'));
    expect(window.location.search).toContain('favorite');

    await user.click(nav().getByRole('button', { name: 'Timeline' }));
    expect(await screen.findByRole('heading', { name: 'Timeline' })).toBeTruthy();
    await waitFor(() => expect(lastSelection(server)).not.toContain('favourite'));
    expect(window.location.search).toBe('');
  });

  it('drops an active filter when Timeline is chosen', async () => {
    window.history.replaceState({}, '', '/?q=meadow');
    const { server, user } = open();
    await card('meadow.jpg');
    expect(lastSelection(server)).toContain('{"name":"meadow"}');

    await user.click(nav().getByRole('button', { name: 'Timeline' }));

    await waitFor(() => expect(lastSelection(server)).not.toContain('meadow'));
    expect(window.location.search).toBe('');
  });

  it('ignores a slow reply for a section which has been left', async () => {
    let release = () => {};
    const slow = new Promise<void>((resolve) => (release = resolve));
    const { server, user } = open(
      { config: { preferences_enabled: true } },
      {
        'GET /api/v1/photos': async ({ query }: { query: URLSearchParams }) => {
          if (!query.get('selection')?.includes('favourite')) return timeline(first);
          await slow;
          return timeline(second);
        }
      }
    );
    await card('meadow.jpg');
    await user.click(nav().getByRole('button', { name: 'Favourites' }));
    await user.click(nav().getByRole('button', { name: 'Timeline' }));
    await card('meadow.jpg');

    release();
    await new Promise((resolve) => setTimeout(resolve, 20));

    expect(server.calls('GET /api/v1/photos').length).toBeGreaterThan(1);
    expect(screen.queryByRole('button', { name: 'Open harbour.jpg' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Open meadow.jpg' })).toBeTruthy();
  });
});
