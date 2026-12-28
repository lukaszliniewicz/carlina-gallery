import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, status } from '../test/fake-server';
import { session as signedIn } from '../test/fixtures';
import { login, requestJSON } from './auth';
import { session } from './session.svelte';

const refused = status(401, { error: { code: 'authentication_required', message: '' } });
const another = () => ({ ...signedIn(), csrf_token: 'the-next-one' });

describe('the session', () => {
  beforeEach(() => session.signedIn(signedIn()));

  it('ends when the server does not accept it any more', async () => {
    fakeServer({ 'GET /api/v1/sources': refused });
    await expect(requestJSON(fetch, '/api/v1/sources')).rejects.toThrow();
    expect(session.phase).toBe('signed out');
    expect(session.expired).toBe(true);
  });

  it('stays when a late answer is about an earlier one', async () => {
    const { promise, resolve } = Promise.withResolvers<Response>();
    fakeServer({ 'GET /api/v1/sources': () => promise });
    const late = requestJSON(fetch, '/api/v1/sources');
    session.signedIn(another());
    resolve(refused);
    await expect(late).rejects.toThrow();
    expect(session.current?.csrf_token).toBe('the-next-one');
  });

  it('stays when a wrong password is refused after another way to sign in has worked', async () => {
    const { promise, resolve } = Promise.withResolvers<Response>();
    fakeServer({ 'POST /api/v1/auth/logout': status(204), 'POST /api/v1/auth/login': () => promise });
    await session.signOut();
    const wrong = login('ada', 'a wrong password');
    session.signedIn(another());
    resolve(refused);
    await expect(wrong).rejects.toThrow();
    expect(session.phase).toBe('signed in');
  });

  it('ends only once, however often somebody asks', async () => {
    const { promise, resolve } = Promise.withResolvers<Response>();
    const server = fakeServer({ 'POST /api/v1/auth/logout': () => promise });
    const both = Promise.all([session.signOut(), session.signOut()]);
    resolve(status(204));
    await both;
    expect(server.calls('POST /api/v1/auth/logout')).toHaveLength(1);
    expect(session.phase).toBe('signed out');
  });

  it('opens once, also when somebody tries again meanwhile', async () => {
    const { promise, resolve } = Promise.withResolvers<Response>();
    const server = fakeServer({ 'GET /api/v1/config/public': () => promise, 'GET /api/v1/auth/session': signedIn() });
    const both = Promise.all([session.open(), session.open()]);
    resolve(status(503));
    await both;
    expect(server.calls('GET /api/v1/config/public')).toHaveLength(1);
    expect(session.phase).toBe('unreachable');
  });

  it('leaves nothing under way when it could not open, because the server ends a session that it does not know', async () => {
    let left: AbortSignal | null | undefined;
    vi.stubGlobal('fetch', (path: string, init: RequestInit) => {
      if (path.endsWith('/config/public')) return Promise.resolve(status(503));
      left = init.signal;
      return new Promise(() => {});
    });
    await session.open();
    expect([session.phase, left?.aborted]).toEqual(['unreachable', true]);
  });
});
