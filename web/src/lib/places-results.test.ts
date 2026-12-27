import { describe, expect, it, vi } from 'vitest';

import {
  createPlacesResult,
  getPlacesResultTimeline,
  isPlacesResultCreation,
  normalizePlacesResultID
} from './places-results';
import type { Fetcher } from './auth';

const resultID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const bounds = { west: 18, south: 49, east: 20, north: 51 };

describe('Places result API client', () => {
  it('creates an opaque result with the exact bounded request contract', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ result_id: resultID }), { status: 200 }));
    await expect(createPlacesResult('map-token', bounds, 'csrf-token', fetcher)).resolves.toBe(resultID);
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/places/results');
    expect(init).toEqual(expect.objectContaining({
      method: 'POST',
      credentials: 'same-origin',
      cache: 'no-store',
      body: JSON.stringify({ kind: 'viewport', bbox: [18, 49, 20, 51] }),
      headers: {
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-CSRF-Token': 'csrf-token',
        'X-Carlina-Map-Filter': 'map-token'
      }
    }));
    expect(String(url)).not.toContain('map-token');
  });

  it('rejects malformed or extra creation fields and canonicalizes only opaque UUIDs', () => {
    expect(isPlacesResultCreation({ result_id: resultID })).toBe(true);
    expect(isPlacesResultCreation({ result_id: resultID, expires_at: 'private' })).toBe(false);
    expect(normalizePlacesResultID('AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA')).toBe(resultID);
    expect(normalizePlacesResultID('aaaaaaaa-aaaa-0aaa-8aaa-aaaaaaaaaaaa')).toBeUndefined();
    expect(normalizePlacesResultID('aaaaaaaa-aaaa-4aaa-7aaa-aaaaaaaaaaaa')).toBeUndefined();
    expect(normalizePlacesResultID('not-a-result')).toBeUndefined();
  });

  it('loads a frozen result Timeline with pagination only', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ items: [], sort: 'filename_ascending' }), { status: 200 }));
    await expect(getPlacesResultTimeline(resultID, {
      limit: 24,
      cursor: 'opaque cursor'
    }, fetcher)).resolves.toEqual({ items: [], sort: 'filename_ascending' });
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/places/results/' + resultID + '?limit=24&cursor=opaque+cursor');
    expect(init).toEqual(expect.objectContaining({ credentials: 'same-origin', cache: 'no-store' }));
    expect(String(url)).not.toMatch(/(?:bbox|token|source|folder|library_id|album|sort|favorite|rating|tag|capture|date_basis|direction)/i);
    // Runtime callers cannot widen a frozen result even if stale query-shaped
    // state survives in an older component instance.
    await expect(getPlacesResultTimeline(resultID, { q: 'mountain lake', albumID: resultID } as never, fetcher)).resolves.toEqual({ items: [], sort: 'filename_ascending' });
    expect(String(vi.mocked(fetcher).mock.calls[1][0])).toBe('/api/v1/places/results/' + resultID);
  });

  it('rejects an ordinary Timeline shape without the sealed result sort', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ items: [] }), { status: 200 }));
    await expect(getPlacesResultTimeline(resultID, {}, fetcher)).rejects.toMatchObject({ code: 'invalid_places_result' });
  });

  it('uses generic errors that do not echo selector details', async () => {
    const token = 'secret-map-token';
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ error: { message: 'raw 18,49,20,51 ' + token } }), { status: 400 }));
    await expect(createPlacesResult(token, bounds, 'csrf-token', fetcher)).rejects.toThrow('Places could not open this map area.');
    await expect(createPlacesResult(token, bounds, 'csrf-token', fetcher)).rejects.not.toThrow(token);
  });
});
