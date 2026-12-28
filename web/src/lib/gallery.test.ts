import { describe, expect, it, vi } from 'vitest';

import {
  deepZoomCacheURL,
  deepZoomInfoURL,
  deepZoomServiceURL,
  getDeepZoomInfo,
  getDownloadManifest,
  getTimeline,
  isDeepZoomInfo,
  isDeepZoomCacheReclaimResult,
  isDownloadManifest,
  isTimelineItem,
  originalURL,
  prepareDeepZoom,
  reclaimDeepZoomCache,
  type Fetcher,
  type TimelineItem,
  type TimelineQuery
} from './gallery';
import { photo as fixturePhoto, timeline as answer, uuid } from '../test/fixtures';

const item: TimelineItem = {
  asset_id: '00000000-0000-4000-8000-000000000001',
  revision_id: '00000000-0000-4000-8000-000000000002',
  library_id: '00000000-0000-4000-8000-000000000003',
  library_name: 'Carlina',
  filename: 'flower.jpg',
  width: 1200,
  height: 800,
  captured_local: '2026-08-04T13:00:00',
  capture_provenance: 'camera',
  capture_precision: 'second',
  created_at: '2026-08-04T12:00:00Z',
  date_basis: 'capture',
  previews: { small: { id: 'preview-id', width: 540, height: 360 } }
};

const deepZoomAssetID = '00000000-0000-4000-8000-000000000001';
const deepZoomInfo = {
  '@context': 'http://iiif.io/api/image/3/context.json',
  protocol: 'http://iiif.io/api/image',
  type: 'ImageService3',
  profile: 'level0',
  id: `/api/v1/gallery/assets/${deepZoomAssetID}/deep-zoom`,
  asset_id: deepZoomAssetID,
  revision_id: '00000000-0000-4000-8000-000000000002',
  width: 1025,
  height: 513,
  tiles: [{ width: 512, scaleFactors: [1, 2, 4] }],
  preferredFormats: ['jpg'],
  state: 'queued',
  tiles_total: 9,
  tiles_ready: 0,
  created: true
};

describe('gallery API client', () => {
  const json = (body: unknown) => new Response(JSON.stringify(body), { status: 200 });

  async function asked(query: TimelineQuery) {
    const fetcher = vi.fn<Fetcher>(async () => json(answer()));
    await getTimeline(query, fetcher);
    const url = new URL(String(fetcher.mock.calls[0]![0]), 'http://localhost');
    expect(url.pathname).toBe('/api/v1/photos');
    const { selection, ...rest } = Object.fromEntries(url.searchParams);
    return { ...rest, ...(selection ? { selection: JSON.parse(selection) } : {}) };
  }

  it('asks for all photos without a selection', async () => {
    expect(await asked({ limit: 60, cursor: 'place+' })).toEqual({ limit: '60', after: 'place+' });
  });

  it('puts all filters into one selection', async () => {
    const [library, other, album, folder, tag] = [1, 2, 3, 4, 5].map(uuid);
    expect(await asked({
      libraryIDs: [library!, other!], albumID: album, folder: { id: folder!, subfolders: true }, sourceKind: 'nextcloud_dav', location: 'absent',
      text: 'market square', q: 'lake "north shore"', captureAfter: '2026-01-02T03:04:05.000Z',
      tagIDs: [tag!], tagBranchIDs: [tag!.replace('5', '6')], analysisTagIDs: [tag!.replace('5', '7')], analysisTagBranchIDs: [tag!.replace('5', '8')],
      favorite: true, ratingMin: 5, libraryFavorite: true, libraryRatingMin: 2, sort: 'import_oldest'
    })).toEqual({
      sort: 'added_oldest',
      selection: {
        all: [
          { any: [{ library }, { library: other }] }, { album }, { folder, subfolders: true }, { source: 'nextcloud' }, { located: false },
          { words: 'market square' }, { name: 'lake "north shore"' }, { taken: { from: '2026-01-02T03:04:05.000' } },
          { tag, from: 'people' }, { tag: uuid(6), below: true, from: 'people' }, { tag: uuid(7), from: 'ai' }, { tag: uuid(8), below: true, from: 'ai' },
          { favourite: 'mine' }, { rating: { min: 5, of: 'mine' } }, { favourite: 'library' }, { rating: { min: 2, of: 'library' } }
        ]
      }
    });
  });

  it('asks for any clause of an expression', async () => {
    const expression = { version: 1 as const, root: { anyOf: [{ filenameTerms: ['summer lake', 'dawn'], tagIDs: [uuid(5)] }, { captureBefore: '2026-02-03T04:05:06Z' }] } };
    const { selection } = await asked({ expression, sort: 'filename_ascending' }) as { selection: { any: unknown[] } };
    expect(selection.any).toHaveLength(2);
    expect(selection.any).toContainEqual({ all: [{ name: '"summer lake" "dawn"' }, { tag: uuid(5), from: 'people' }] });
    expect(selection.any).toContainEqual({ taken: { before: '2026-02-03T04:05:06' } });
  });

  it.each([
    [{ q: 'ab' }, 'Each filename term must be between 3 and 64 characters.'],
    [{ albumID: 'not-an-album' }, 'Album identity must be a valid UUID.'],
    [{ albumID: uuid(3), expression: { version: 1 as const, root: { anyOf: [{ filenameTerms: ['summer lake'] }, { filenameTerms: ['forest'] }] } } },
      'Boolean expression cannot be combined with this catalog context.']
  ])('refuses a filter before it asks the server %#', async (query, message) => {
    const fetcher = vi.fn<Fetcher>();
    await expect(getTimeline(query, fetcher)).rejects.toThrow(message);
    expect(fetcher).not.toHaveBeenCalled();
  });

  it('shows the clock, the day or that there is no date', async () => {
    const photos = [
      { ...item, capture_offset_minutes: -210 }, { ...item, captured_local: '2026-08-04T12:00:00', capture_precision: 'day' as const }, fixturePhoto(1)
    ];
    const page = await getTimeline({}, async () => json({ ...answer(...photos), next: 'further' }));
    expect(page.next_cursor).toBe('further');
    expect(page.items.map((photo) => [photo.date_basis, photo.captured_local, photo.capture_precision, photo.capture_offset_minutes])).toEqual([
      ['capture', '2026-08-04T13:00:00', 'second', -210],
      ['capture', '2026-08-04T12:00:00', 'day', undefined],
      ['import_fallback', undefined, undefined, undefined]
    ]);
    const { capture_provenance: _from, library_name: _library, ...listed } = item;
    expect((await getTimeline({}, async () => json(answer(item)))).items).toEqual([listed]);
    expect((await getTimeline({ sort: 'import_newest' }, async () => json(answer(item)))).items[0]!.date_basis).toBe('import');
  });

  it('shows a photo whatever its name', async () => {
    const odd = { ...item, filename: 'line\nbreak \\ .jpg ' };
    expect((await getTimeline({}, async () => json(answer(odd)))).items[0]!.filename).toBe(odd.filename);
  });

  it('reports the status of an error answer without a JSON body', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response('<h1>Unauthorized</h1>', { status: 401 }));
    await expect(getTimeline({}, fetcher)).rejects.toMatchObject({ name: 'APIError', status: 401 });
  });

  it('rejects an answer without what a photo needs', async () => {
    for (const change of [{ id: 'one' }, { taken: '2026-08-04T13:00:00Z' }, { offset: 900 }, { width: 0 }, { previews: null }]) {
      const { photos: [photo], ...rest } = answer(item);
      await expect(getTimeline({}, async () => json({ ...rest, photos: [{ ...photo, ...change }] }))).rejects.toThrow('invalid list of photos');
    }
  });

  it('accepts a photo with a date from any source, and one without', () => {
    const { captured_local: _clock, capture_provenance: _from, capture_precision: _precision, ...undated } = item;
    expect(isTimelineItem({ ...undated, date_basis: 'import_fallback' })).toBe(true);
    for (const facts of [
      { capture_provenance: 'camera' }, { capture_provenance: 'camera', captured_local: '2026-08-04T13:00:00.125', capture_offset_minutes: 120 },
      { capture_provenance: 'correction', capture_offset_minutes: -210 }, { capture_provenance: 'name', capture_precision: 'day' },
      { capture_provenance: 'file' }, { date_basis: 'import' }
    ]) expect(isTimelineItem({ ...item, ...facts })).toBe(true);
  });

  it.each([
    { capture_provenance: 'not-a-provenance' },
    { capture_provenance: undefined },
    { capture_precision: undefined },
    { captured_local: undefined },
    { captured_local: '2026-08-04T13:00:00Z' },
    { captured_local: '2026-02-30T13:00:00' },
    { captured_local: '2026-08-04T13:00:00.1234567890' },
    { capture_offset_minutes: 900 },
    { captured_at: '2026-08-04T11:00:00Z' }
  ])('rejects a malformed date %#', (facts) => {
    expect(isTimelineItem({ ...item, ...facts })).toBe(false);
  });

  it('keeps opaque object identities in same-origin paths', () => {
    expect(originalURL('asset/with slash')).toBe('/api/v1/gallery/assets/asset%2Fwith%20slash/original');
    expect(originalURL('asset/with slash', 'revision/with slash')).toBe(
      '/api/v1/gallery/assets/asset%2Fwith%20slash/original?revision_id=revision%2Fwith%20slash'
    );
    expect(deepZoomServiceURL('asset/with slash')).toBe('/api/v1/gallery/assets/asset%2Fwith%20slash/deep-zoom');
    expect(deepZoomInfoURL('asset/with slash')).toBe('/api/v1/gallery/assets/asset%2Fwith%20slash/deep-zoom/info.json');
    expect(deepZoomCacheURL('asset/with slash')).toBe('/api/v1/gallery/assets/asset%2Fwith%20slash/deep-zoom/cache');
  });

  it('loads a strict revision-bound download manifest only from the scoped endpoint', async () => {
    const assetID = '00000000-0000-4000-8000-000000000001';
    const options = {
      asset_id: assetID,
      revision_id: '00000000-0000-4000-8000-000000000002',
      filename: 'negative scan.tiff',
      media_type: 'image/tiff',
      bytes: 3_145_728,
      width: 5200,
      height: 3700,
      range_supported: true
    };
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(options), { status: 200 }));

    await expect(getDownloadManifest(assetID, fetcher)).resolves.toEqual(options);
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe(`/api/v1/gallery/assets/${assetID}/download-options`);
    expect(init).toEqual(
      expect.objectContaining({
        credentials: 'same-origin',
        headers: { Accept: 'application/json' }
      })
    );
  });

  it.each([
    {
      asset_id: '00000000-0000-4000-8000-000000000001',
      revision_id: '00000000-0000-4000-8000-000000000002',
      filename: 'unsafe/name.nef',
      media_type: 'image/x-nikon-nef',
      bytes: 1,
      width: 1,
      height: 1,
      range_supported: true
    },
    {
      asset_id: '00000000-0000-4000-8000-000000000001',
      revision_id: '00000000-0000-4000-8000-000000000002',
      filename: 'safe.nef',
      media_type: 'image/x-nikon-nef',
      bytes: 1,
      width: 1,
      height: 1,
      range_supported: false
    },
    {
      asset_id: '00000000-0000-4000-8000-000000000001',
      revision_id: '00000000-0000-4000-8000-000000000002',
      filename: 'safe.nef',
      media_type: 'not a media type',
      bytes: 1,
      width: 1,
      height: 1,
      range_supported: true
    },
    {
      asset_id: '00000000-0000-4000-8000-000000000001',
      revision_id: '00000000-0000-4000-8000-000000000002',
      filename: 'safe.nef',
      media_type: 'image/x-nikon-nef',
      bytes: 1,
      width: 1,
      height: 1,
      range_supported: true,
      path: '/private/original'
    }
  ])('rejects malformed download manifests %#', (options) => {
    expect(isDownloadManifest(options)).toBe(false);
  });

  it('rejects a manifest that does not bind to the visible current revision', async () => {
    const assetID = '00000000-0000-4000-8000-000000000001';
    const payload = {
      asset_id: assetID, revision_id: '00000000-0000-4000-8000-000000000002', filename: 'safe.jpg', media_type: 'image/jpeg',
      bytes: 1, width: 1, height: 1, range_supported: true
    };
    await expect(getDownloadManifest(assetID, async () => new Response(JSON.stringify(payload)), undefined,
      '00000000-0000-4000-8000-000000000003')).rejects.toThrow('invalid download manifest');
  });

  it('prepares original pixels with exact empty JSON, CSRF, and same-origin credentials', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(deepZoomInfo), { status: 202 }));

    await expect(prepareDeepZoom(deepZoomAssetID, 'csrf-token', fetcher)).resolves.toEqual(deepZoomInfo);

    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe(`/api/v1/gallery/assets/${deepZoomAssetID}/deep-zoom/prepare`);
    expect(init).toEqual(
      expect.objectContaining({
        method: 'POST',
        credentials: 'same-origin',
        headers: expect.objectContaining({
          Accept: 'application/json',
          'Content-Type': 'application/json',
          'X-CSRF-Token': 'csrf-token'
        }),
        body: '{}'
      })
    );
  });

  it('loads original-pixel info from the fixed same-origin route', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...deepZoomInfo, state: 'ready', tiles_ready: 9 }), { status: 200 }));

    await expect(getDeepZoomInfo(deepZoomAssetID, fetcher)).resolves.toMatchObject({ state: 'ready', tiles_ready: 9 });

    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe(`/api/v1/gallery/assets/${deepZoomAssetID}/deep-zoom/info.json`);
    expect(init).toEqual(expect.objectContaining({ credentials: 'same-origin', headers: { Accept: 'application/json' } }));
  });

  it('schedules only generated original-pixel cache removal with a bodyless CSRF DELETE', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ state: 'queued' }), { status: 202 }));

    await expect(reclaimDeepZoomCache(deepZoomAssetID, 'csrf-token', fetcher)).resolves.toEqual({ state: 'queued' });

    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe(`/api/v1/gallery/assets/${deepZoomAssetID}/deep-zoom/cache`);
    expect(init).toEqual(
      expect.objectContaining({
        method: 'DELETE',
        credentials: 'same-origin',
        headers: { Accept: 'application/json', 'X-CSRF-Token': 'csrf-token' }
      })
    );
    expect(init).not.toHaveProperty('body');
  });

  it('rejects a successful cache-removal response outside the closed state contract', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ state: 'complete' }), { status: 200 }));

    await expect(reclaimDeepZoomCache(deepZoomAssetID, 'csrf-token', fetcher)).rejects.toThrow(
      'invalid original-pixels cache response'
    );
  });

  it.each([{ state: 'queued' }, { state: 'deleting' }, { state: 'unchanged' }])(
    'accepts the closed deep-zoom cache reclamation state %#',
    (result) => {
      expect(isDeepZoomCacheReclaimResult(result)).toBe(true);
    }
  );

  it.each([
    {},
    { state: 'complete' },
    { state: 'queued', asset_id: deepZoomAssetID },
    { state: 'unchanged', details: 'private object key' }
  ])('rejects malformed deep-zoom cache reclamation response %#', (result) => {
    expect(isDeepZoomCacheReclaimResult(result)).toBe(false);
  });

  it.each([
    { ...deepZoomInfo, extra: true },
    { ...deepZoomInfo, '@context': 'https://iiif.io/api/image/3/context.json' },
    { ...deepZoomInfo, id: 'https://example.test/api/v1/gallery/assets/else/deep-zoom' },
    { ...deepZoomInfo, id: `/api/v1/gallery/assets/${deepZoomAssetID}/deep-zoom?share=yes` },
    { ...deepZoomInfo, asset_id: '00000000-0000-4000-8000-000000000099' },
    { ...deepZoomInfo, revision_id: 'not-a-revision' },
    { ...deepZoomInfo, tiles: [{ width: 512, scaleFactors: [1, 2] }] },
    { ...deepZoomInfo, tiles: [{ width: 256, scaleFactors: [1, 2, 4] }] },
    { ...deepZoomInfo, preferredFormats: ['png'] },
    { ...deepZoomInfo, state: 'unexpected' },
    { ...deepZoomInfo, state: 'ready', tiles_ready: 8 },
    { ...deepZoomInfo, tiles_total: 4097 }
  ])('rejects malformed or non-private original-pixels descriptor %#', (info) => {
    expect(isDeepZoomInfo(info, deepZoomAssetID)).toBe(false);
  });
});
