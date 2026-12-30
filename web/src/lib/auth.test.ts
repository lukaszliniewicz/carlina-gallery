import { describe, expect, it, vi } from 'vitest';

import {
  canCreateInitialLibrary,
  cancelNextcloudFlow,
  createInitialLibrary,
  createUser,
  disconnectNextcloud,
  getSession,
  login,
  logout,
  pollNextcloudFlow,
  revokeMembership,
  setMembership,
  startNextcloudFlow,
  type Fetcher
} from './auth';

describe('identity API client', () => {
  it('loads an anonymous session without inventing credentials', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ authenticated: false }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await expect(getSession(fetcher)).resolves.toEqual({ authenticated: false });
    expect(fetcher).toHaveBeenCalledWith(
      '/api/v1/auth/session',
      expect.objectContaining({ credentials: 'same-origin' })
    );
  });

  it('sends login credentials only in a JSON body', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ authenticated: true, csrf_token: 'csrf' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await login('carlina', 'long password', fetcher);
    const [, init] = vi.mocked(fetcher).mock.calls[0];
    expect(init?.method).toBe('POST');
    expect(init?.body).toBe(JSON.stringify({ username: 'carlina', password: 'long password' }));
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).not.toContain('password');
  });

  it('binds mutation requests to the in-memory CSRF token', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ authenticated: false }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await logout('csrf-token', fetcher);
    expect(fetcher).toHaveBeenCalledWith(
      '/api/v1/auth/logout',
      expect.objectContaining({
        method: 'POST',
        headers: expect.objectContaining({ 'X-CSRF-Token': 'csrf-token' })
      })
    );
  });

  it('only offers first-library onboarding to an administrator without memberships', () => {
    const session = authenticatedSession();
    expect(canCreateInitialLibrary(session)).toBe(true);
    expect(canCreateInitialLibrary({ ...session, memberships: [membership()] })).toBe(false);
    expect(canCreateInitialLibrary({ ...session, user: { ...session.user, system_role: 'user' } })).toBe(false);
  });

  it('creates the initial library with its name and the CSRF token', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ membership: membership(), created: true }), {
        status: 201,
        headers: { 'Content-Type': 'application/json' }
      })
    );

    await expect(createInitialLibrary('My photos', 'csrf-library', fetcher)).resolves.toEqual({
      membership: membership(),
      created: true
    });
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(url).toBe('/api/v1/onboarding/library');
    expect(init?.method).toBe('POST');
    expect(init?.body).toBe(JSON.stringify({ name: 'My photos', language: 'en' }));
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-library');
    expect(String(url)).not.toContain('csrf-library');
  });

  it('creates users through the administrator contract', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ id: 'user-id', display_name: 'A', system_role: 'user' }), {
        status: 201,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await createUser(
      { username: 'new.user', display_name: 'New User', system_role: 'user', password: 'password' },
      'csrf',
      fetcher
    );
    const [, init] = vi.mocked(fetcher).mock.calls[0];
    expect(init?.body).toContain('new.user');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf');
  });

  it('preserves structured API failures', async () => {
    const fetcher: Fetcher = async () =>
      new Response(
        JSON.stringify({ error: { code: 'invalid_credentials', message: 'Incorrect' } }),
        { status: 401, headers: { 'Content-Type': 'application/json' } }
      );
    await expect(login('x', 'y', fetcher)).rejects.toMatchObject({
      status: 401,
      code: 'invalid_credentials',
      message: 'Incorrect'
    });
  });

  it('keeps Nextcloud flow secrets in request bodies and binds linking to CSRF', async () => {
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      if (String(input).includes('/flows/') && init?.method === 'DELETE') {
        return new Response(null, { status: 204 });
      }
      return new Response(JSON.stringify({ state: 'pending' }), {
        status: 202,
        headers: { 'Content-Type': 'application/json' }
      });
    });
    await startNextcloudFlow('link', 'csrf-link', fetcher);
    let [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).not.toContain('csrf');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-link');

    await pollNextcloudFlow('flow/id', 'browser-secret', '', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[1];
    expect(String(url)).toContain('flow%2Fid/poll');
    expect(String(url)).not.toContain('browser-secret');
    expect(init?.body).toBe(JSON.stringify({ browser_secret: 'browser-secret' }));

    await cancelNextcloudFlow('flow/id', 'browser-secret', 'csrf-cancel', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[2];
    expect(String(url)).toContain('flow%2Fid');
    expect(String(url)).not.toContain('browser-secret');
    expect(init?.method).toBe('DELETE');
    expect(init?.body).toBe(JSON.stringify({ browser_secret: 'browser-secret' }));
    expect(init?.keepalive).toBe(true);
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-cancel');

    await disconnectNextcloud('connector/id', 'csrf-delete', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[3];
    expect(String(url)).toContain('connector%2Fid');
    expect(init?.method).toBe('DELETE');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-delete');
  });

  it('updates and revokes memberships with encoded identifiers and CSRF', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ library_id: 'library/id', role: 'contributor' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await setMembership('library/id', 'user/id', 'contributor', 'coarse', 4, 'csrf-membership', fetcher);
    let [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toContain('library%2Fid/members/user%2Fid');
    expect(init?.method).toBe('PUT');
    expect(init?.body).toBe(JSON.stringify({ role: 'contributor', location_precision: 'coarse', revision: 4 }));
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-membership');

    await revokeMembership('library/id', 'user/id', 'csrf-revoke', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[1];
    expect(String(url)).toContain('library%2Fid/members/user%2Fid');
    expect(init?.method).toBe('DELETE');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-revoke');
  });
});

function authenticatedSession() {
  const user = {
    id: 'admin-id',
    username: 'admin',
    display_name: 'Administrator',
    state: 'active' as const,
    system_role: 'admin' as const,
    created_at: '2026-08-13T12:00:00Z',
    updated_at: '2026-08-13T12:00:00Z'
  };
  return {
    authenticated: true as const,
    user,
    session: {
      id: 'session-id',
      user,
      created_at: '2026-08-13T12:00:00Z',
      last_seen_at: '2026-08-13T12:00:00Z',
      idle_expires_at: '2026-08-13T13:00:00Z',
      absolute_expires_at: '2026-08-14T12:00:00Z'
    },
    memberships: [],
    csrf_token: 'csrf'
  };
}

function membership() {
  return {
    library_id: 'library-id',
    library_key: 'my-photos',
    library_name: 'My photos',
    role: 'owner' as const,
    location_precision: 'exact' as const,
    revision: 1
  };
}
