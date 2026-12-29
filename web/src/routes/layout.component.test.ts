import { cleanup, render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import App from '../test/App.svelte';
import { fakeServer, status } from '../test/fake-server';
import { appRoutes, library, session } from '../test/fixtures';

const size = HTMLElement.prototype as { clientWidth?: number };

beforeEach(() => {
  // There is no layout here, so the wall gets its width from this.
  Object.defineProperty(size, 'clientWidth', { configurable: true, get: () => 1100 });
  return () => delete size.clientWidth;
});

function open(options: Parameters<typeof appRoutes>[0] = {}, extra: Record<string, unknown> = {}) {
  const server = fakeServer({ ...appRoutes(options), ...extra });
  render(App);
  return { server, user: userEvent.setup() };
}

const photos = async () => (await screen.findAllByRole('link', { name: 'Photo, 28 July 2024 at 12:00' }))[0];
const nobody = { 'GET /api/v1/auth/session': { authenticated: false } };

describe('opening the gallery', () => {
  it('explains a wrong password, then signs in without keeping the password', async () => {
    let attempts = 0;
    const { server, user } = open({}, {
      ...nobody,
      'POST /api/v1/auth/login': () =>
        ++attempts === 1 ? status(401, { error: { code: 'invalid_credentials', message: 'No.' } })
          : attempts === 2 ? status(429, { error: { code: 'too_many_sign_ins', message: 'No.' } }) : session()
    });
    await user.type(await screen.findByLabelText('Username'), 'ada');
    await user.type(screen.getByLabelText('Password'), 'wrong-test-password');
    await user.click(screen.getByRole('button', { name: 'Sign in' }));
    expect((await screen.findByRole('alert')).textContent).toMatch(/^The username or the password is wrong\./);
    expect(screen.getByLabelText<HTMLInputElement>('Password').value).toBe('');

    await user.type(screen.getByLabelText('Password'), 'right-test-password');
    await user.click(screen.getByRole('button', { name: 'Sign in' }));
    expect(await screen.findByText(/^Too many wrong passwords/)).toBeTruthy();

    await user.type(screen.getByLabelText('Password'), 'right-test-password');
    await user.click(screen.getByRole('button', { name: 'Sign in' }));
    expect(await photos()).toBeTruthy();
    expect(server.calls('POST /api/v1/auth/login')[2].body).toEqual({ username: 'ada', password: 'right-test-password' });
    // The browser only remembers that nothing is left to offer in this gallery.
    await waitFor(() => expect({ ...localStorage }).toEqual({ 'steps-behind': 'previews search faces family' }));
    expect(sessionStorage.length).toBe(0);
  });

  it('explains why a gallery that was left alone needs a restart, and goes on after it', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server } = open({}, { ...nobody, 'GET /api/v1/setup': { administrator_needed: true, closed: true } });
    expect(await screen.findByRole('heading', { name: 'This gallery is waiting for a restart' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Create account' })).toBeNull();
    server.on('GET /api/v1/setup', { administrator_needed: true, closed: false });
    await vi.advanceTimersByTimeAsync(5_100);
    expect(await screen.findByRole('button', { name: 'Create account' })).toBeTruthy();
    vi.useRealTimers();
  });

  it('lets the first visitor of a new gallery create the administrator', async () => {
    let attempts = 0;
    const { server, user } = open({}, {
      ...nobody,
      'GET /api/v1/setup': { administrator_needed: true, closed: false },
      'POST /api/v1/setup/administrator': () =>
        ++attempts === 1 ? status(400, { error: { code: 'invalid_identity_input', message: 'No.' } }) : session()
    });
    await user.type(await screen.findByLabelText('Your name'), 'Ada');
    await user.type(screen.getByLabelText('Username'), 'Ada');
    await user.type(screen.getByLabelText('Password'), 'long-test-password');
    await user.type(screen.getByLabelText('Repeat the password'), 'another-password');
    await user.click(screen.getByRole('button', { name: 'Create account' }));
    expect(screen.getByRole('alert').textContent).toBe('The two passwords are different.');
    expect(server.calls('POST /api/v1/setup/administrator')).toHaveLength(0);

    await user.clear(screen.getByLabelText('Repeat the password'));
    await user.type(screen.getByLabelText('Repeat the password'), 'long-test-password');
    await user.click(screen.getByRole('button', { name: 'Create account' }));
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe('Check the name, the username and the password.'));
    await user.click(screen.getByRole('button', { name: 'Create account' }));
    expect(await photos()).toBeTruthy();
    expect(server.calls('POST /api/v1/setup/administrator')[1].body).toEqual({
      username: 'ada', display_name: 'Ada', password: 'long-test-password'
    });
  });

  it('shows the sign-in page when somebody else has just set up the gallery', async () => {
    const { user } = open({}, {
      ...nobody,
      'GET /api/v1/setup': { administrator_needed: true, closed: false },
      'POST /api/v1/setup/administrator': status(409, { error: { code: 'setup_complete', message: 'No.' } })
    });
    await user.type(await screen.findByLabelText('Your name'), 'Eve');
    await user.type(screen.getByLabelText('Username'), 'eve');
    await user.type(screen.getByLabelText('Password'), 'long-test-password');
    await user.type(screen.getByLabelText('Repeat the password'), 'long-test-password');
    await user.click(screen.getByRole('button', { name: 'Create account' }));
    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeTruthy();
  });

  it('asks an administrator for the first library and everybody else to wait', async () => {
    const { server, user } = open({ session: session({ memberships: [] }) }, {
      'POST /api/v1/onboarding/library': () => {
        server.on('GET /api/v1/auth/session', session());
        return { membership: library, created: true };
      }
    });
    const name = await screen.findByLabelText('Name of the library');
    await user.clear(name);
    await user.type(name, 'Family photos');
    await user.click(screen.getByRole('button', { name: 'Create library' }));
    expect(await photos()).toBeTruthy();
    expect(server.calls('POST /api/v1/onboarding/library')[0].body).toEqual({ name: 'Family photos', language: 'en' });
  });

  it('tells a person without a library whom to ask', async () => {
    const { server, user } = open(
      { session: session({ user: { system_role: 'user' }, memberships: [] }) },
      { 'POST /api/v1/auth/logout': status(204) }
    );
    expect(await screen.findByRole('heading', { name: 'You have no library yet' })).toBeTruthy();
    expect(screen.queryByLabelText('Name of the library')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Sign out' }));
    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeTruthy();
    expect(server.calls('POST /api/v1/auth/logout')[0].headers.get('X-CSRF-Token')).toBe('test-csrf-token');
  });

  it('lists the keys on every page, also on one without a bar', async () => {
    HTMLDialogElement.prototype.showModal = function () { this.open = true; };
    window.history.replaceState({}, '', '/photo/1');
    const { user } = open();
    await screen.findByText('A settings page');
    await user.keyboard('?');
    expect(await screen.findByRole('dialog', { name: 'Keys' })).toBeTruthy();
    window.history.replaceState({}, '', '/');
  });

  it('lets an administrator without a library into the settings, and nobody else', async () => {
    window.history.replaceState({}, '', '/settings/accounts');
    open({ session: session({ memberships: [] }) });
    expect(await screen.findByText('A settings page')).toBeTruthy();
    cleanup();
    open({ session: session({ user: { system_role: 'user' }, memberships: [] }) });
    expect(await screen.findByRole('heading', { name: 'You have no library yet' })).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Settings' })).toBeNull();
  });

  it('says that the server does not answer, and opens when it does', async () => {
    const { server, user } = open({}, { 'GET /api/v1/auth/session': status(503) });
    await user.click(await screen.findByRole('button', { name: 'Try again' }));
    server.on('GET /api/v1/auth/session', session());
    await user.click(await screen.findByRole('button', { name: 'Try again' }));
    expect(await photos()).toBeTruthy();
  });
});

describe('a session that has ended', () => {
  const expired = status(401, { error: { code: 'authentication_required', message: 'Expired.' } });

  it('leads to the sign-in page, with a reason, from the list of photos', async () => {
    open({}, { 'GET /api/v1/photos/months': expired });
    expect(await screen.findByText(/^You have been signed out\./)).toBeTruthy();
    expect(screen.queryByRole('navigation')).toBeNull();
  });

  it('is noticed by any other request, too', async () => {
    const { user } = open({}, { 'GET /api/v1/photos/suggestions': expired });
    await photos();
    await user.type(screen.getByRole('combobox'), 'sea');
    expect(await screen.findByText(/^You have been signed out\./)).toBeTruthy();
  });
});
