import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import Page from './+page.svelte';
import { fakeServer, status } from '../test/fake-server';
import { appRoutes, library, photo, viewerRoutes, session, timeline, uuid } from '../test/fixtures';

const first = photo(1, 'meadow.jpg');
const second = photo(2, 'harbour.jpg');
const photos = [first, second];

function open(options: Parameters<typeof appRoutes>[0] = {}, extra: Record<string, unknown> = {}) {
  const server = fakeServer({ ...appRoutes({ photos, ...options }), ...viewerRoutes(first), ...extra });
  const user = userEvent.setup();
  render(Page);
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

describe('signing in', () => {
  it('explains a wrong password, then signs in without keeping the password', async () => {
    let attempts = 0;
    const { server, user } = open(
      {},
      {
        'GET /api/v1/auth/session': { authenticated: false },
        'POST /api/v1/auth/login': () =>
          ++attempts === 1
            ? status(401, { error: { code: 'invalid_credentials', message: 'No.' } })
            : session()
      }
    );

    await user.type(await screen.findByLabelText('Username'), 'ada');
    await user.type(screen.getByLabelText('Password'), 'wrong-test-password');
    await user.click(screen.getByRole('button', { name: 'Sign in' }));
    expect((await screen.findByRole('alert')).textContent).toBe('That username or password was not accepted.');
    expect((screen.getByLabelText('Password') as HTMLInputElement).value).toBe('');

    await user.type(screen.getByLabelText('Password'), 'right-test-password');
    await user.click(screen.getByRole('button', { name: 'Sign in' }));
    expect(await card('meadow.jpg')).toBeTruthy();
    expect(server.calls('POST /api/v1/auth/login')[1].body).toEqual({
      username: 'ada',
      password: 'right-test-password'
    });
    expect([localStorage.length, sessionStorage.length]).toEqual([0, 0]);
  });

  it('lets the first visitor of a new gallery create the administrator', async () => {
    let attempts = 0;
    const { server, user } = open(
      {},
      {
        'GET /api/v1/auth/session': { authenticated: false },
        'GET /api/v1/setup': { administrator_needed: true },
        'POST /api/v1/setup/administrator': () =>
          ++attempts === 1
            ? status(400, { error: { code: 'invalid_identity_input', message: 'No.' } })
            : session()
      }
    );

    await user.type(await screen.findByLabelText('Your name'), 'Ada');
    await user.type(screen.getByLabelText('Username'), 'Ada');
    await user.type(screen.getByLabelText('Password, at least 12 characters'), 'long-test-password');
    await user.type(screen.getByLabelText('Repeat the password'), 'another-password');
    await user.click(screen.getByRole('button', { name: 'Create account' }));
    expect(screen.getByRole('alert').textContent).toBe('The two passwords are different.');
    expect(server.calls('POST /api/v1/setup/administrator')).toHaveLength(0);

    await user.clear(screen.getByLabelText('Repeat the password'));
    await user.type(screen.getByLabelText('Repeat the password'), 'long-test-password');
    await user.click(screen.getByRole('button', { name: 'Create account' }));
    await waitFor(() =>
      expect(screen.getByRole('alert').textContent).toBe('Please check the name, the username and the password.')
    );
    await user.click(screen.getByRole('button', { name: 'Create account' }));

    expect(await card('meadow.jpg')).toBeTruthy();
    expect(server.calls('POST /api/v1/setup/administrator')[1].body).toEqual({
      username: 'ada',
      display_name: 'Ada',
      password: 'long-test-password'
    });
    expect([localStorage.length, sessionStorage.length]).toEqual([0, 0]);
  });

  it('shows the sign-in screen when somebody else has just set up the gallery', async () => {
    const { user } = open(
      {},
      {
        'GET /api/v1/auth/session': { authenticated: false },
        'GET /api/v1/setup': { administrator_needed: true },
        'POST /api/v1/setup/administrator': status(409, { error: { code: 'setup_complete', message: 'No.' } })
      }
    );

    await user.type(await screen.findByLabelText('Your name'), 'Eve');
    await user.type(screen.getByLabelText('Username'), 'eve');
    await user.type(screen.getByLabelText('Password, at least 12 characters'), 'long-test-password');
    await user.type(screen.getByLabelText('Repeat the password'), 'long-test-password');
    await user.click(screen.getByRole('button', { name: 'Create account' }));

    expect(await screen.findByRole('heading', { name: 'Welcome to Carlina' })).toBeTruthy();
  });

  it('returns to the sign-in screen when the timeline finds the session expired', async () => {
    open({}, { 'GET /api/v1/gallery/timeline': status(401, { error: { code: 'session_expired', message: 'Expired.' } }) });

    expect(await screen.findByRole('heading', { name: 'Welcome to Carlina' })).toBeTruthy();
  });

  it('returns to the sign-in screen when the session has expired', async () => {
    const { user } = open(
      { config: { albums_enabled: true } },
      {
        [`GET /api/v1/libraries/${library.library_id}/albums`]: status(401, {
          error: { code: 'session_expired', message: 'Expired.' }
        })
      }
    );
    await card('meadow.jpg');

    await user.click(nav().getByRole('button', { name: 'Albums' }));

    expect(await screen.findByRole('heading', { name: 'Welcome to Carlina' })).toBeTruthy();
    expect(screen.queryByRole('navigation')).toBeNull();
  });
});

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
  const lastTimeline = (server: ReturnType<typeof fakeServer>) =>
    Object.fromEntries(server.calls('GET /api/v1/gallery/timeline').at(-1)!.query);

  it('shows the whole timeline again after Favourites', async () => {
    const { server, user } = open({ config: { preferences_enabled: true } });
    await card('meadow.jpg');

    await user.click(nav().getByRole('button', { name: 'Favourites' }));
    expect(await screen.findByRole('heading', { name: 'Favourites' })).toBeTruthy();
    await waitFor(() => expect(lastTimeline(server).favorite).toBe('1'));
    expect(window.location.search).toContain('favorite');

    await user.click(nav().getByRole('button', { name: 'Timeline' }));
    expect(await screen.findByRole('heading', { name: 'Timeline' })).toBeTruthy();
    await waitFor(() => expect(lastTimeline(server).favorite).toBeUndefined());
    expect(window.location.search).toBe('');
  });

  it('drops an active filter when Timeline is chosen', async () => {
    window.history.replaceState({}, '', '/?q=meadow');
    const { server, user } = open();
    await card('meadow.jpg');
    expect(lastTimeline(server).q).toBe('meadow');

    await user.click(nav().getByRole('button', { name: 'Timeline' }));

    await waitFor(() => expect(lastTimeline(server).q).toBeUndefined());
    expect(window.location.search).toBe('');
  });

  it('ignores a slow reply for a section which has been left', async () => {
    let release = () => {};
    const slow = new Promise<void>((resolve) => (release = resolve));
    const { server, user } = open(
      { config: { preferences_enabled: true } },
      {
        'GET /api/v1/gallery/timeline': async ({ query }: { query: URLSearchParams }) => {
          if (!query.has('favorite')) return timeline(first);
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

    expect(server.calls('GET /api/v1/gallery/timeline').length).toBeGreaterThan(1);
    expect(screen.queryByRole('button', { name: 'Open harbour.jpg' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Open meadow.jpg' })).toBeTruthy();
  });
});

describe('administration', () => {
  it.each([
    ['admin', true],
    ['user', false]
  ] as const)('offers People and access to a %s: %s', async (role, offered) => {
    const { user } = open({ session: session({ user: { system_role: role } }) });
    await card('meadow.jpg');

    await user.click(screen.getByRole('button', { name: 'Open account menu' }));

    expect(screen.getByRole('button', { name: 'Account and libraries' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'People and access' }) !== null).toBe(offered);
  });
});
