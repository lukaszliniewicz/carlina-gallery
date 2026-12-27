import { describe, expect, it, vi } from 'vitest';

import {
  boundPlacesFilmstripPointIDs,
  createPlacesFilmstripRequest,
  getPlacesFilmstrip,
  isPlacesFilmstripResponse,
  MAX_PLACES_FILMSTRIP_ITEMS,
  PLACES_FILMSTRIP_CONTRACT_VERSION,
  type PlacesFilmstripResponse
} from './places-filmstrip';
import type { TimelineItem } from './gallery';

const item: TimelineItem = {
  asset_id: 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa',
  revision_id: 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb',
  library_id: 'cccccccc-cccc-4ccc-8ccc-cccccccccccc',
  library_name: 'My photos',
  filename: 'walk.jpg',
  width: 1600,
  height: 1200,
  created_at: '2026-08-26T10:00:00Z',
  date_basis: 'import',
  focal_x: 0.5,
  focal_y: 0.5,
  derivatives: []
};

const response: PlacesFilmstripResponse = {
  contract_version: PLACES_FILMSTRIP_CONTRACT_VERSION,
  kind: 'points',
  released_count: 1,
  truncated: false,
  items: [{ feature_id: 'photo:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa:1', item }]
};

describe('Places filmstrip client', () => {
  it('caps a busy point viewport while pinning the point the user activated', () => {
    const featureIDs = Array.from({ length: MAX_PLACES_FILMSTRIP_ITEMS + 1 }, (_, index) =>
      `photo:00000000-0000-4000-8000-${index.toString(16).padStart(12, '0')}:1`
    );
    const bounded = boundPlacesFilmstripPointIDs(featureIDs, featureIDs.at(-1)!);
    expect(bounded).toHaveLength(MAX_PLACES_FILMSTRIP_ITEMS);
    expect(bounded.at(-1)).toBe(featureIDs.at(-1));
    expect(bounded).not.toContain(featureIDs[MAX_PLACES_FILMSTRIP_ITEMS - 1]);
  });

  it('normalizes bounded requests without exposing the token in the URL', () => {
    expect(createPlacesFilmstripRequest('points', {
      west: 190,
      south: -90,
      east: 550,
      north: 90
    }, 18.9, ['photo:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa:1'])).toEqual({
      kind: 'points',
      bbox: [-180, -85.05112878, 180, 85.05112878],
      zoom: 18,
      feature_ids: ['photo:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa:1']
    });
    expect(createPlacesFilmstripRequest('cluster', {
      west: 10,
      south: 40,
      east: 11,
      north: 41
    }, 30, 'cluster:0123456789abcdef0123456789abcdef')).toMatchObject({ kind: 'cluster', zoom: 22, feature_id: 'cluster:0123456789abcdef0123456789abcdef' });
  });

  it('rejects duplicate and over-cap point identities before making a request', () => {
    expect(() => createPlacesFilmstripRequest('points', {
      west: 10,
      south: 40,
      east: 11,
      north: 41
    }, 18, ['photo:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa:1', 'photo:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa:1'])).toThrow('unique');
    expect(() => createPlacesFilmstripRequest('points', {
      west: 10,
      south: 40,
      east: 11,
      north: 41
    }, 18, Array.from({ length: MAX_PLACES_FILMSTRIP_ITEMS + 1 }, (_, index) => `photo:${index}`))).toThrow('at most');
  });

  it('uses one authenticated no-store POST with the exact bounded body', async () => {
    const fetcher = vi.fn(async () => new Response(JSON.stringify(response), {
      status: 200,
      headers: { 'Content-Type': 'application/json' }
    }));
    const request = createPlacesFilmstripRequest('points', {
      west: 10,
      south: 40,
      east: 11,
      north: 41
    }, 18, ['photo:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa:1']);
    await expect(getPlacesFilmstrip('opaque-filter', request, fetcher)).resolves.toEqual(response);
    expect(fetcher).toHaveBeenCalledWith('/api/v1/maps/filmstrip', expect.objectContaining({
      method: 'POST',
      credentials: 'same-origin',
      cache: 'no-store',
      body: JSON.stringify(request),
      headers: expect.objectContaining({
        'X-Carlina-Map-Filter': 'opaque-filter',
        'Content-Type': 'application/json'
      })
    }));
  });

  it('rejects malformed, duplicate, over-cap, and wrong-kind responses', () => {
    expect(isPlacesFilmstripResponse(response)).toBe(true);
    expect(isPlacesFilmstripResponse({ ...response, unexpected: true })).toBe(false);
    expect(isPlacesFilmstripResponse({ ...response, items: [...response.items, ...response.items] })).toBe(false);
    expect(isPlacesFilmstripResponse({ ...response, kind: 'cluster' })).toBe(false);
    expect(isPlacesFilmstripResponse({ ...response, released_count: 0 })).toBe(false);
    expect(isPlacesFilmstripResponse({ ...response, truncated: true })).toBe(false);
    expect(isPlacesFilmstripResponse({
      ...response,
      kind: 'cluster',
      feature_id: 'cluster:0123456789abcdef0123456789abcdef',
      released_count: 1,
      truncated: false
    })).toBe(false);
    expect(isPlacesFilmstripResponse({
      ...response,
      kind: 'cluster',
      feature_id: 'cluster:0123456789abcdef0123456789abcdef',
      released_count: 1,
      truncated: true
    })).toBe(false);
    expect(isPlacesFilmstripResponse({
      ...response,
      kind: 'cluster',
      feature_id: 'cluster:0123456789abcdef0123456789abcdef',
      released_count: 2,
      truncated: true
    })).toBe(true);
    expect(isPlacesFilmstripResponse({
      ...response,
      items: Array.from({ length: MAX_PLACES_FILMSTRIP_ITEMS + 1 }, (_, index) => ({
        feature_id: `photo:${index}`,
        item
      }))
    })).toBe(false);
  });

  it('propagates caller cancellation to an in-flight request', async () => {
    const controller = new AbortController();
    const fetcher = vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => await new Promise<Response>((_resolve, reject) => {
      const abort = () => reject(new DOMException('aborted', 'AbortError'));
      if (init?.signal?.aborted) abort();
      else init?.signal?.addEventListener('abort', abort, { once: true });
    }));
    const request = createPlacesFilmstripRequest('points', {
      west: 10,
      south: 40,
      east: 11,
      north: 41
    }, 18, ['photo:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa:1']);
    const pending = getPlacesFilmstrip('opaque-filter', request, fetcher, controller.signal);
    controller.abort();
    await expect(pending).rejects.toMatchObject({ name: 'AbortError' });
  });
});
