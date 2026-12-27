import { describe, expect, it, vi } from 'vitest';

import {
  administratorPayload,
  claimBootstrap,
  createBootstrapAdministrator,
  getBootstrapStatus,
  parseBootstrapStatus,
  type BootstrapAdministratorInput
} from './bootstrap';
import type { Fetcher } from './auth';

const claimed = { state: 'claimed', expires_at: '2026-08-11T12:00:00Z' } as const;

describe('bootstrap API client', () => {
  it('reads a claimed status with same-origin, no-store cookies', async () => {
    const fetcher: Fetcher = vi.fn(async () => json(claimed));

    await expect(getBootstrapStatus(fetcher)).resolves.toEqual(claimed);
    expect(fetcher).toHaveBeenCalledWith(
      '/api/v1/bootstrap/status',
      expect.objectContaining({ method: 'GET', credentials: 'same-origin', cache: 'no-store' })
    );
  });

  it('rejects unknown or malformed status responses', () => {
    expect(() => parseBootstrapStatus({ state: 'claimed', expires_at: 'not-a-date' })).toThrow(
      'Unexpected bootstrap status response'
    );
    expect(() => parseBootstrapStatus({ state: 'pending' })).toThrow('Unexpected bootstrap status response');
    expect(parseBootstrapStatus({ state: 'closed', proof: 'must-not-project' })).toEqual({ state: 'closed' });
  });

  it('sends a proof only in the exact claim JSON body', async () => {
    const fetcher: Fetcher = vi.fn(async () => json(claimed, 201));

    await expect(claimBootstrap('one-time-proof', fetcher)).resolves.toEqual(claimed);
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).not.toContain('one-time-proof');
    expect(init?.body).toBe(JSON.stringify({ proof: 'one-time-proof' }));
    expect(init?.credentials).toBe('same-origin');
  });

  it('preserves the generic unavailable result without exposing a proof', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      json({ error: { code: 'bootstrap_unavailable', message: 'Unavailable' } }, 409)
    );

    await expect(claimBootstrap('proof-not-in-url', fetcher)).rejects.toMatchObject({
      status: 409,
      code: 'bootstrap_unavailable'
    });
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).not.toContain('proof-not-in-url');
  });

  it('does not project a confirmation or blank email into administrator payloads', () => {
    const input: BootstrapAdministratorInput = {
      username: 'carlina',
      display_name: 'Carlina Admin',
      email: '',
      password: 'password only belongs in the request'
    };

    expect(administratorPayload(input)).toEqual({
      username: 'carlina',
      display_name: 'Carlina Admin',
      password: 'password only belongs in the request'
    });
    expect(administratorPayload(input)).not.toHaveProperty('password_confirmation');
  });

  it('accepts a standard authenticated session after administrator creation', async () => {
    const session = {
      authenticated: true,
      user: user(),
      session: {
        id: 'session-1',
        user: user(),
        created_at: '2026-08-11T12:00:00Z',
        last_seen_at: '2026-08-11T12:00:00Z',
        idle_expires_at: '2026-08-11T13:00:00Z',
        absolute_expires_at: '2026-08-12T12:00:00Z'
      },
      memberships: [],
      csrf_token: 'csrf'
    };
    const fetcher: Fetcher = vi.fn(async () => json(session));

    await expect(
      createBootstrapAdministrator(
        { username: 'admin', display_name: 'Admin', email: 'admin@example.test', password: 'new-password' },
        fetcher
      )
    ).resolves.toEqual(session);
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).not.toContain('new-password');
    expect(init?.body).toBe(
      JSON.stringify({
        username: 'admin',
        display_name: 'Admin',
        email: 'admin@example.test',
        password: 'new-password'
      })
    );
  });

  it('rejects an unknown administrator response rather than inventing a session', async () => {
    const fetcher: Fetcher = async () => json({ authenticated: true, csrf_token: 'not-enough' });

    await expect(
      createBootstrapAdministrator({ username: 'admin', display_name: 'Admin', password: 'new-password' }, fetcher)
    ).rejects.toThrow('Unexpected bootstrap administrator response');
  });
});

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' }
  });
}

function user() {
  return {
    id: 'user-1',
    username: 'admin',
    display_name: 'Admin',
    state: 'active',
    system_role: 'admin',
    created_at: '2026-08-11T12:00:00Z',
    updated_at: '2026-08-11T12:00:00Z'
  };
}
