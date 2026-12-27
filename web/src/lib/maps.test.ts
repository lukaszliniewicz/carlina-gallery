import { describe, expect, it, vi } from 'vitest';

import {
  getMapConfig,
  getMapViewport,
  MAPLIBRE_VERSION,
  MAX_MERCATOR_LATITUDE,
  normalizeMapBounds,
  type Fetcher
} from './maps';

describe('map API client', () => {
  it('accepts the exact pinned MapLibre configuration', async () => {
    const fetcher: Fetcher = vi.fn(
      async () =>
        new Response(
          JSON.stringify({
            contract_version: 'places-v1',
            enabled: true,
            renderers: [
              {
                id: 'open',
                engine: 'maplibre-gl-js',
                version: MAPLIBRE_VERSION
              }
            ],
            profile: {
              id: 'local-fixture',
              style_url: '/api/v1/maps/style',
              attribution: 'Fixture',
              bounds: [-180, -85, 180, 85],
              center: [19.5, 50.1],
              initial_zoom: 4,
              vector: true,
              satellite: false,
              hybrid: false,
              external_requests: false
            }
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
    );
    await expect(getMapConfig(fetcher)).resolves.toMatchObject({
      enabled: true
    });
  });

  it('rejects a renderer version outside the tested contract', async () => {
    const fetcher: Fetcher = vi.fn(
      async () =>
        new Response(
          JSON.stringify({
            contract_version: 'places-v1',
            enabled: true,
            renderers: [{ id: 'open', engine: 'maplibre-gl-js', version: '6.2.0' }],
            profile: {
              id: 'local-fixture',
              style_url: '/api/v1/maps/style',
              attribution: 'Fixture',
              bounds: [-180, -85, 180, 85],
              center: [19.5, 50.1],
              initial_zoom: 4,
              vector: true,
              satellite: false,
              hybrid: false,
              external_requests: false
            }
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
    );
    await expect(getMapConfig(fetcher)).rejects.toThrow('Unexpected map configuration');
  });

  it.each([
    ['unknown profile id', { id: 'fixture' }],
    ['external style URL', { style_url: 'https://tiles.example.test/style.json' }],
    ['scheme-relative style URL', { style_url: '//tiles.example.test/style.json' }],
    ['ambiguous style path', { style_url: '/api/v1/maps/./style' }],
    ['style query', { style_url: '/api/v1/maps/style?token=secret' }],
    ['non-ASCII style path', { style_url: '/maps/żółć.json' }],
    ['style environment quote', { style_url: "/maps/'style'.json" }],
    ['non-plain attribution', { attribution: 'Fixture\nProvider' }],
    ['attribution markup', { attribution: '<Fixture>' }],
    ['attribution environment quote', { attribution: 'Open "data"' }],
    ['attribution environment apostrophe', { attribution: "Provider's data" }],
    ['attribution environment escape', { attribution: 'Open\\data' }],
    ['attribution byte order mark', { attribution: 'Open\ufeffdata' }],
    ['attribution supplementary noncharacter', { attribution: 'Open\u{1fffe}data' }],
    ['credentialed attribution URL', { attribution_url: 'https://user:pass@example.test/credits' }],
    ['attribution URL environment quote', { attribution_url: "https://example.test/provider's-credits" }],
    ['out-of-range centre', { center: [19.5, 90] }],
    ['centre outside bounds', { center: [40, 50.1] }],
    ['inverted bounds', { bounds: [20, -85, 10, 85] }],
    ['degenerate bounds', { bounds: [14, 48, 14, 55] }],
    ['inconsistent zoom limits', { min_zoom: 10, max_zoom: 4 }],
    ['unsupported capability', { satellite: true }],
    ['unknown profile field', { unsafe_provider_token: 'secret' }]
  ])('rejects %s', async (_name, overrides) => {
    const fetcher: Fetcher = vi.fn(
      async () =>
        new Response(
          JSON.stringify({
            contract_version: 'places-v1',
            enabled: true,
            renderers: [
              {
                id: 'open',
                engine: 'maplibre-gl-js',
                version: MAPLIBRE_VERSION
              }
            ],
            profile: {
              id: 'open-vector',
              style_url: '/api/v1/maps/style',
              attribution: 'Fixture',
              center: [19.5, 50.1],
              initial_zoom: 4,
              bounds: [14, 48, 25, 55],
              vector: true,
              satellite: false,
              hybrid: false,
              external_requests: false,
              ...overrides
            }
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
    );
    await expect(getMapConfig(fetcher)).rejects.toThrow('Unexpected map configuration');
  });

  it('accepts a bounded open-vector profile with visible attribution and optional camera limits', async () => {
    const fetcher: Fetcher = vi.fn(
      async () =>
        new Response(
          JSON.stringify({
            contract_version: 'places-v1',
            enabled: true,
            renderers: [
              {
                id: 'open',
                engine: 'maplibre-gl-js',
                version: MAPLIBRE_VERSION
              }
            ],
            profile: {
              id: 'open-vector',
              style_url: '/maps/open/style.json',
              attribution: 'Open data contributors',
              attribution_url: 'https://example.test/credits',
              center: [19.5, 50.1],
              initial_zoom: 6,
              bounds: [14, 48, 25, 55],
              min_zoom: 3,
              max_zoom: 18,
              vector: true,
              satellite: false,
              hybrid: false,
              external_requests: false
            }
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
    );
    await expect(getMapConfig(fetcher)).resolves.toMatchObject({
      profile: {
        id: 'open-vector',
        attribution_url: 'https://example.test/credits',
        bounds: [14, 48, 25, 55],
        min_zoom: 3,
        max_zoom: 18
      }
    });
  });

  it('sends the short-lived filter in a header and validates GeoJSON', async () => {
    const fetcher: Fetcher = vi.fn(
      async () =>
        new Response(
          JSON.stringify({
            type: 'FeatureCollection',
            contract_version: 'places-v1',
            zoom: 8,
            bounds: [170, -10, -170, 10],
            features: [
              {
                type: 'Feature',
                id: 'cluster:opaque',
                geometry: { type: 'Point', coordinates: [179.8, 2] },
                properties: { kind: 'cluster', count: 3, precision: 'exact' }
              }
            ],
            truncated: false
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
    );

    await expect(
      getMapViewport('short-lived-filter', { west: 170, south: -10, east: 190, north: 10 }, 8.9, fetcher)
    ).resolves.toMatchObject({ zoom: 8 });
    expect(fetcher).toHaveBeenCalledWith(
      expect.stringContaining('bbox=170%2C-10%2C-170%2C10'),
      expect.objectContaining({
        headers: expect.objectContaining({
          'X-Carlina-Map-Filter': 'short-lived-filter'
        })
      })
    );
    expect(String(vi.mocked(fetcher).mock.calls[0]?.[0])).not.toContain('short-lived-filter');
  });

  it('normalizes wrapped and full-world viewports', () => {
    expect(normalizeMapBounds({ west: 170, south: -90, east: 190, north: 90 })).toEqual({
      west: 170,
      south: -MAX_MERCATOR_LATITUDE,
      east: -170,
      north: MAX_MERCATOR_LATITUDE
    });
    expect(normalizeMapBounds({ west: -200, south: -10, east: 200, north: 10 })).toEqual({
      west: -180,
      south: -10,
      east: 180,
      north: 10
    });
  });

  it('rejects an absent filter before making a request', async () => {
    const fetcher: Fetcher = vi.fn();
    await expect(getMapViewport('', { west: -10, south: -10, east: 10, north: 10 }, 2, fetcher)).rejects.toThrow(
      'authenticated map filter'
    );
    expect(fetcher).not.toHaveBeenCalled();
  });

  it('propagates caller cancellation to an in-flight viewport request', async () => {
    const controller = new AbortController();
    const fetcher: Fetcher = vi.fn(async (_input, init) => await new Promise<Response>((_resolve, reject) => {
      const abort = () => reject(new DOMException('aborted', 'AbortError'));
      if (init?.signal?.aborted) abort();
      else init?.signal?.addEventListener('abort', abort, { once: true });
    }));
    const pending = getMapViewport('short-lived-filter', { west: -10, south: -10, east: 10, north: 10 }, 2, fetcher, controller.signal);
    controller.abort();
    await expect(pending).rejects.toMatchObject({ name: 'AbortError' });
  });
});
