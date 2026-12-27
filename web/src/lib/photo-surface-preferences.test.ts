import { describe, expect, it, vi } from 'vitest';

import { type Fetcher } from './auth';
import {
  DEFAULT_PHOTO_SURFACE_PREFERENCES,
  PhotoSurfacePreferenceController,
  decodePhotoSurfacePreferences,
  getPhotoSurfacePreferences,
  updatePhotoSurfacePreferences,
  type PhotoSurfacePreferences,
  type PhotoSurfacePreferenceSyncState
} from './photo-surface-preferences';

const defaults: PhotoSurfacePreferences = { ...DEFAULT_PHOTO_SURFACE_PREFERENCES };

function response(generation: number, preferences: PhotoSurfacePreferences = defaults): Response {
  return new Response(JSON.stringify({ generation, ...preferences }), {
    headers: { 'Content-Type': 'application/json' }
  });
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((resolvePromise, rejectPromise) => {
    resolve = resolvePromise;
    reject = rejectPromise;
  });
  return { promise, resolve, reject };
}

async function settle() {
  await new Promise((resolve) => setTimeout(resolve, 0));
  await Promise.resolve();
  await Promise.resolve();
  await Promise.resolve();
  await new Promise((resolve) => setTimeout(resolve, 0));
}

describe('photo-surface preference wire contract', () => {
  it('decodes only the exact generation/layout/thumbnail/details response', () => {
    expect(decodePhotoSurfacePreferences({ generation: 4, ...defaults })).toEqual({ generation: 4, ...defaults });
    expect(() => decodePhotoSurfacePreferences({ generation: 4, ...defaults, user_id: 'private' })).toThrow(
      'photo-surface preference response is invalid'
    );
    expect(() => decodePhotoSurfacePreferences({ generation: 4, ...defaults, show_details: 'yes' })).toThrow(
      'photo-surface preference response is invalid'
    );
    expect(() => decodePhotoSurfacePreferences({ generation: -1, ...defaults })).toThrow(
      'photo-surface preference response is invalid'
    );
  });

  it('uses the authenticated no-store GET and CSRF whole-snapshot PUT contract', async () => {
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      if (init?.method === 'PUT') return response(5, { layout: 'grid', thumbnail_size: 'spacious', show_details: false });
      return response(4);
    });

    await expect(getPhotoSurfacePreferences(fetcher)).resolves.toEqual({ generation: 4, ...defaults });
    const getCall = vi.mocked(fetcher).mock.calls[0];
    expect(String(getCall[0])).toBe('/api/v1/preferences/photo-surface');
    expect(getCall[1]?.cache).toBe('no-store');

    const next = { layout: 'grid' as const, thumbnail_size: 'spacious' as const, show_details: false };
    await expect(updatePhotoSurfacePreferences(next, 4, 'csrf-value', fetcher)).resolves.toEqual({ generation: 5, ...next });
    const putCall = vi.mocked(fetcher).mock.calls[1];
    expect(String(putCall[0])).toBe('/api/v1/preferences/photo-surface');
    expect(putCall[1]?.method).toBe('PUT');
    expect(putCall[1]?.cache).toBe('no-store');
    expect(putCall[1]?.body).toBe(JSON.stringify({ expected_generation: 4, ...next }));
    expect((putCall[1]?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-value');
  });
});

describe('photo-surface preference synchronizer', () => {
  it('keeps a local edit made while hydration is pending and persists it against the loaded generation', async () => {
    const get = deferred<Response>();
    const put = deferred<Response>();
    const fetcher: Fetcher = vi.fn(async (_input, init) => (init?.method === 'PUT' ? put.promise : get.promise));
    const states: PhotoSurfacePreferenceSyncState[] = [];
    const controller = new PhotoSurfacePreferenceController({
      fetcher,
      onStateChange: (state) => states.push(state)
    });
    controller.start({ sessionID: 'session-a', csrfToken: 'csrf-a' });

    const edited = { layout: 'grid' as const, thumbnail_size: 'comfortable' as const, show_details: true };
    controller.setDesired(edited);
    get.resolve(response(8, defaults));
    await settle();
    expect(states.at(-1)?.preferences).toEqual(edited);
    expect(vi.mocked(fetcher).mock.calls).toHaveLength(2);
    expect(JSON.parse(String(vi.mocked(fetcher).mock.calls[1][1]?.body))).toEqual({ expected_generation: 8, ...edited });
    put.resolve(response(9, edited));
    await settle();
    expect(controller.getState()).toMatchObject({ preferences: edited, generation: 9, phase: 'idle', canRetry: false });
  });

  it('allows one active PUT and coalesces rapid edits into one latest queued PUT', async () => {
    const get = deferred<Response>();
    const firstPut = deferred<Response>();
    const secondPut = deferred<Response>();
    let putCount = 0;
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      if (init?.method !== 'PUT') return get.promise;
      putCount += 1;
      return putCount === 1 ? firstPut.promise : secondPut.promise;
    });
    const controller = new PhotoSurfacePreferenceController({ fetcher });
    controller.start({ sessionID: 'session-a', csrfToken: 'csrf-a' });
    get.resolve(response(1));
    await settle();

    const first = { layout: 'grid' as const, thumbnail_size: 'compact' as const, show_details: true };
    const latest = { layout: 'grid' as const, thumbnail_size: 'spacious' as const, show_details: false };
    controller.setDesired(first);
    await settle();
    controller.setDesired({ ...first, show_details: false });
    controller.setDesired(latest);
    await settle();
    expect(putCount).toBe(1);
    firstPut.resolve(response(2, first));
    await settle();
    expect(putCount).toBe(2);
    expect(JSON.parse(String(vi.mocked(fetcher).mock.calls[2][1]?.body))).toEqual({ expected_generation: 2, ...latest });
    secondPut.resolve(response(3, latest));
    await settle();
    expect(controller.getState()).toMatchObject({ preferences: latest, generation: 3, phase: 'idle' });
  });

  it('drops an obsolete queued snapshot when the user returns to the active write', async () => {
    const firstPut = deferred<Response>();
    let putCount = 0;
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      if (init?.method !== 'PUT') return response(1);
      putCount += 1;
      return firstPut.promise;
    });
    const controller = new PhotoSurfacePreferenceController({ fetcher });
    controller.start({ sessionID: 'session-a', csrfToken: 'csrf-a' });
    await settle();

    const active = { layout: 'grid' as const, thumbnail_size: 'comfortable' as const, show_details: true };
    const queued = { layout: 'grid' as const, thumbnail_size: 'spacious' as const, show_details: false };
    controller.setDesired(active);
    await settle();
    controller.setDesired(queued);
    controller.setDesired(active);
    await settle();
    expect(putCount).toBe(1);
    firstPut.resolve(response(2, active));
    await settle();
    expect(putCount).toBe(1);
    expect(controller.getState()).toMatchObject({ preferences: active, generation: 2, phase: 'idle' });
  });

  it('discards a stale response when the authenticated session is replaced', async () => {
    const firstGet = deferred<Response>();
    const secondGet = deferred<Response>();
    let getCount = 0;
    const fetcher: Fetcher = vi.fn(async () => {
      getCount += 1;
      return getCount === 1 ? firstGet.promise : secondGet.promise;
    });
    const controller = new PhotoSurfacePreferenceController({ fetcher });
    controller.start({ sessionID: 'session-a', csrfToken: 'csrf-a' });
    controller.start({ sessionID: 'session-b', csrfToken: 'csrf-b' });
    firstGet.resolve(response(99, { layout: 'grid', thumbnail_size: 'spacious', show_details: false }));
    secondGet.resolve(response(2, { layout: 'grid', thumbnail_size: 'compact', show_details: false }));
    await settle();
    expect(controller.getState()).toMatchObject({
      preferences: { layout: 'grid', thumbnail_size: 'compact', show_details: false },
      generation: 2,
      phase: 'idle'
    });
  });

  it('adopts canonical state after a generation conflict and saves only after a fresh interaction', async () => {
    const reads = [deferred<Response>(), deferred<Response>()];
    const writes = [deferred<Response>(), deferred<Response>()];
    let readCount = 0;
    let writeCount = 0;
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      if (init?.method === 'PUT') return writes[writeCount++].promise;
      return reads[readCount++].promise;
    });
    const conflicts = vi.fn();
    const controller = new PhotoSurfacePreferenceController({ fetcher, onConflict: conflicts });
    controller.start({ sessionID: 'session-a', csrfToken: 'csrf-a' });
    reads[0].resolve(response(1));
    await settle();
    const desired = { layout: 'grid' as const, thumbnail_size: 'comfortable' as const, show_details: true };
    controller.setDesired(desired);
    await settle();
    writes[0].resolve(new Response(JSON.stringify({ error: { code: 'photo_surface_preferences_conflict' } }), { status: 409 }));
    await settle();
    expect(conflicts).toHaveBeenCalledOnce();
    const canonical = { layout: 'mosaic' as const, thumbnail_size: 'spacious' as const, show_details: false };
    reads[1].resolve(response(4, canonical));
    await settle();
    expect(writeCount).toBe(1);
    expect(controller.getState()).toMatchObject({ preferences: canonical, generation: 4, phase: 'idle', notice: 'conflict', canRetry: false });
    const fresh = { layout: 'grid' as const, thumbnail_size: 'spacious' as const, show_details: false };
    controller.setDesired(fresh);
    await settle();
    expect(writeCount).toBe(2);
    expect(JSON.parse(String(vi.mocked(fetcher).mock.calls[3][1]?.body))).toEqual({ expected_generation: 4, ...fresh });
    writes[1].resolve(response(5, fresh));
    await settle();
    expect(controller.getState()).toMatchObject({ preferences: fresh, generation: 5, phase: 'idle', notice: null });
  });

  it('keeps a conflict notice when canonical reload already contains the desired snapshot', async () => {
    const reads = [deferred<Response>(), deferred<Response>()];
    const write = deferred<Response>();
    let readCount = 0;
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      if (init?.method === 'PUT') return write.promise;
      return reads[readCount++].promise;
    });
    const controller = new PhotoSurfacePreferenceController({ fetcher });
    controller.start({ sessionID: 'session-a', csrfToken: 'csrf-a' });
    reads[0].resolve(response(1));
    await settle();
    const desired = { layout: 'grid' as const, thumbnail_size: 'comfortable' as const, show_details: true };
    controller.setDesired(desired);
    await settle();
    write.resolve(new Response(JSON.stringify({ error: { code: 'photo_surface_preferences_conflict' } }), { status: 409 }));
    await settle();
    reads[1].resolve(response(7, desired));
    await settle();
    expect(vi.mocked(fetcher).mock.calls.filter(([, init]) => init?.method === 'PUT')).toHaveLength(1);
    expect(controller.getState()).toMatchObject({ preferences: desired, generation: 7, phase: 'idle', notice: 'conflict', canRetry: false });
  });

  it('exposes an unsaved retry state for transient hydration failure and handles session expiry', async () => {
    const firstRead = deferred<Response>();
    const retryRead = deferred<Response>();
    let readCount = 0;
    const fetcher: Fetcher = vi.fn(async () => {
      readCount += 1;
      return readCount === 1 ? firstRead.promise : retryRead.promise;
    });
    const states: PhotoSurfacePreferenceSyncState[] = [];
    const controller = new PhotoSurfacePreferenceController({ fetcher, onStateChange: (state) => states.push(state) });
    controller.start({ sessionID: 'session-a', csrfToken: 'csrf-a' });
    firstRead.resolve(new Response(JSON.stringify({ error: { code: 'unavailable' } }), { status: 503 }));
    await settle();
    expect(controller.getState()).toMatchObject({ phase: 'unsaved', notice: 'unsaved', canRetry: true });
    controller.retry();
    retryRead.resolve(response(0));
    await settle();
    expect(controller.getState()).toMatchObject({ phase: 'idle', notice: null, canRetry: false });
    expect(states.some((state) => state.notice === 'unsaved')).toBe(true);

    const onSessionExpired = vi.fn();
    const unauthorized = new PhotoSurfacePreferenceController({
      fetcher: async () => new Response(JSON.stringify({ error: { code: 'session_expired' } }), { status: 401 }),
      onSessionExpired
    });
    unauthorized.start({ sessionID: 'session-a', csrfToken: 'csrf-a' });
    await settle();
    expect(unauthorized.getState().phase).toBe('hydrating');
    expect(onSessionExpired).toHaveBeenCalledOnce();
  });

  it('keeps a failed PUT queued for an explicit retry and clears unsaved state after success', async () => {
    const firstWrite = deferred<Response>();
    let writeCount = 0;
    const desired = { layout: 'grid' as const, thumbnail_size: 'comfortable' as const, show_details: true };
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      if (init?.method !== 'PUT') return response(1);
      writeCount += 1;
      return writeCount === 1 ? firstWrite.promise : response(2, desired);
    });
    const controller = new PhotoSurfacePreferenceController({ fetcher });
    controller.start({ sessionID: 'session-a', csrfToken: 'csrf-a' });
    await settle();
    controller.setDesired(desired);
    await settle();
    firstWrite.resolve(new Response(JSON.stringify({ error: { code: 'unavailable' } }), { status: 503 }));
    await settle();
    expect(controller.getState()).toMatchObject({ phase: 'unsaved', notice: 'unsaved', canRetry: true, preferences: desired });
    controller.retry();
    await settle();
    expect(writeCount).toBe(2);
    await settle();
    expect(controller.getState()).toMatchObject({ phase: 'idle', notice: null, canRetry: false, generation: 2, preferences: desired });
  });

  it('resets internal state on stop and does not let an aborted write publish', async () => {
    const write = deferred<Response>();
    const fetcher: Fetcher = vi.fn(async (_input, init) => (init?.method === 'PUT' ? write.promise : response(1)));
    const states: PhotoSurfacePreferenceSyncState[] = [];
    const controller = new PhotoSurfacePreferenceController({ fetcher, onStateChange: (state) => states.push(state) });
    controller.start({ sessionID: 'session-a', csrfToken: 'csrf-a' });
    await settle();
    controller.setDesired({ layout: 'grid', thumbnail_size: 'comfortable', show_details: true });
    await settle();
    controller.stop();
    write.resolve(response(2, { layout: 'grid', thumbnail_size: 'comfortable', show_details: true }));
    await settle();
    expect(controller.getState()).toEqual({ preferences: defaults, generation: 0, phase: 'idle', notice: null, canRetry: false });
  });
});
