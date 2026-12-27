import { describe, expect, it, vi } from 'vitest';

import {
  findPhotoArea,
  getMap,
  getMapViewport,
  mapFont,
  MAX_MERCATOR_LATITUDE,
  normalizeMapBounds,
  saveMap,
  type Fetcher,
  type MapFeature
} from './maps';

describe('map API client', () => {
  it('reads and saves the chosen map', async () => {
    const choice = { style_url: 'https://maps.example.org/style.json' };
    const fetcher: Fetcher = vi.fn(async () => Response.json(choice));
    await expect(getMap(fetcher)).resolves.toEqual(choice);
    await expect(saveMap(choice.style_url, 'token', fetcher)).resolves.toEqual(choice);
    const [url, init] = vi.mocked(fetcher).mock.calls[1];
    expect([url, init?.method, init?.body]).toEqual(['/api/v1/admin/settings/map', 'PUT', JSON.stringify(choice)]);
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('token');
  });

  it('passes on why a map was refused', async () => {
    const refused: Fetcher = async () => Response.json({ error: { code: 'invalid_map_style', message: 'no' } }, { status: 400 });
    await expect(saveMap('x', 'token', refused)).rejects.toMatchObject({ status: 400, code: 'invalid_map_style' });
    await expect(getMap(async () => Response.json({}))).rejects.toThrow('invalid map setting');
  });

  it('labels photo markers in a font of the map', () => {
    const layers = [{}, { layout: { 'text-font': ['get', 'font'] } }, { layout: { 'text-font': ['Noto Sans Italic'] } }, { layout: { 'text-font': ['Noto Sans Regular'] } }];
    expect(mapFont(layers)).toEqual(['Noto Sans Regular']);
    expect(mapFont(layers.slice(0, 3))).toEqual(['Noto Sans Italic']);
    expect(mapFont([{ layout: { 'text-font': ['noto_sans_regular'] } }])).toEqual(['noto_sans_regular']);
    expect(mapFont([])).toEqual(['Open Sans Regular', 'Arial Unicode MS Regular']);
  });

  it('finds the area that contains all photos, also those of a group', async () => {
    const at = (longitude: number, latitude: number, count = 1) => ({
      type: 'Feature', id: `${longitude},${latitude}`, geometry: { type: 'Point', coordinates: [longitude, latitude] },
      properties: { kind: count > 1 ? 'cluster' : 'photo', count, precision: 'exact' }
    }) satisfies MapFeature;
    const answers = (...pages: { features: MapFeature[]; truncated?: boolean }[]): Fetcher => async (input) => {
      const zoom = Number(new URL(String(input), 'http://gallery.test').searchParams.get('zoom'));
      return Response.json({
        type: 'FeatureCollection', contract_version: 'places-v1', zoom, bounds: [-180, -85, 180, 85],
        truncated: false, ...pages[zoom === 3 ? 0 : 1]
      });
    };

    // Two photos 10 degrees apart are one group on a map of the world. Its middle is near neither.
    const near = await findPhotoArea('token', answers({ features: [at(15, 50, 2)] }, { features: [at(10, 50), at(20, 50)] }));
    expect(near).toEqual({ west: 10, south: 50, east: 20, north: 50 });

    const wide = await findPhotoArea('token', answers({ features: [at(15, 50, 9)] }, { features: [], truncated: true }));
    expect(wide!.west).toBeLessThan(10);
    expect(wide!.east).toBeGreaterThan(20);

    expect(await findPhotoArea('token', answers({ features: [] }))).toBeNull();
    expect(await findPhotoArea('token', answers({ features: [at(1, 1)], truncated: true }))).toBeNull();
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
