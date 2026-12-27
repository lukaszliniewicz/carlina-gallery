import { describe, expect, it, vi } from 'vitest';

import {
  derivativeURL,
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
  requestDerivatives,
  type Fetcher
} from './gallery';
import { encodeCatalogExpression } from './catalog-query';

const timeline = {
  items: [
    {
      asset_id: '00000000-0000-4000-8000-000000000001',
      revision_id: '00000000-0000-4000-8000-000000000002',
      library_id: '00000000-0000-4000-8000-000000000003',
      library_name: 'Carlina',
      filename: 'flower.jpg',
      width: 1200,
      height: 800,
      captured_at: '2026-08-04T11:00:00Z',
      created_at: '2026-08-04T12:00:00Z',
      date_basis: 'capture',
      focal_x: 0.5,
      focal_y: 0.5,
      derivatives: [
        {
          id: 'derivative-id',
          recipe: 'catalogue',
          format: 'jxl',
          media_type: 'image/jxl',
          width: 768,
          height: 512,
          bytes: 12345
        }
      ]
    }
  ],
  next_cursor: 'next-page'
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
  it('forwards generated and human tag predicates as separate authenticated parameters', async () => {
    const node = '00000000-0000-4000-8000-000000000101';
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(timeline), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    await getTimeline({ tagIDs: [node], analysisTagIDs: [node], analysisTagBranchIDs: ['00000000-0000-4000-8000-000000000102'] }, fetcher);
    const url = new URL(String(vi.mocked(fetcher).mock.calls[0][0]), 'http://localhost');
    expect(url.searchParams.get('tag')).toBe(node);
    expect(url.searchParams.get('analysis_tag')).toBe(node);
    expect(url.searchParams.get('analysis_tag_branch')).toBe('00000000-0000-4000-8000-000000000102');
  });
  it('reports the status of an error answer without a JSON body', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response('<h1>Unauthorized</h1>', { status: 401 }));
    await expect(getTimeline({}, fetcher)).rejects.toMatchObject({ name: 'APIError', status: 401 });
  });
  it('sends published text and filename terms as distinct predicates', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(timeline), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    await getTimeline({ text: 'market square', q: 'photo', limit: 12 }, fetcher);
    const url = new URL(String(vi.mocked(fetcher).mock.calls[0][0]), 'http://localhost');
    expect(url.searchParams.get('text')).toBe('market square');
    expect(url.searchParams.get('q')).toBe('photo');
  });

  it('encodes scoped keyset timeline queries', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify(timeline), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await expect(
      getTimeline({ libraryIDs: ['library one', 'library/two'], limit: 40, cursor: 'cursor+' }, fetcher)
    ).resolves.toEqual(timeline);
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe(
      '/api/v1/gallery/timeline?library_id=library+one&library_id=library%2Ftwo&limit=40&cursor=cursor%2B'
    );
    expect(init).toEqual(
      expect.objectContaining({
        credentials: 'same-origin',
        headers: {
          Accept: 'application/json',
          'X-Carlina-Derivative-Negotiation': '3',
          'X-Carlina-Capture-Facts': '3'
        }
      })
    );
  });

  it('serializes the exact root Timeline request without stale filters or a cursor', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ items: [] }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await getTimeline(
      {
        libraryIDs: [
          '00000000-0000-4000-8000-000000000003',
          '00000000-0000-4000-8000-000000000004'
        ],
        dateBasis: 'capture',
        direction: 'newest',
        limit: 60
      },
      fetcher
    );

    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/gallery/timeline?library_id=00000000-0000-4000-8000-000000000003&library_id=00000000-0000-4000-8000-000000000004&limit=60'
    );
  });

  it('serializes private and library preference predicates conjunctively', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ items: [] }), { status: 200 }));
    await getTimeline({ favorite: true, ratingMin: 5, libraryFavorite: true, libraryRatingMin: 2, limit: 12 }, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/gallery/timeline?favorite=1&rating_min=5&library_favorite=1&library_rating_min=2&limit=12'
    );
  });

  it('serializes the opaque album predicate and rejects malformed programmatic IDs', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ items: [] }), { status: 200 }));
    await getTimeline({ albumID: 'AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA', limit: 12 }, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/gallery/timeline?album=aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa&limit=12'
    );
    await expect(getTimeline({ albumID: 'not-an-album' }, fetcher)).rejects.toThrow('Album identity must be a valid UUID.');
  });

  it('serializes the canonical filename/effective-capture filters and omits default sort', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify(timeline), { status: 200, headers: { 'Content-Type': 'application/json' } })
    );
    await getTimeline({
      q: 'mountain lake',
      captureAfter: '2026-01-02T03:04:05.000Z',
      captureBefore: '2026-02-03T04:05:06.000Z',
      sort: 'filename_ascending',
      limit: 12
    }, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/gallery/timeline?q=mountain+lake&capture_after=2026-01-02T03%3A04%3A05.000Z&capture_before=2026-02-03T04%3A05%3A06.000Z&sort=filename_ascending&limit=12'
    );
  });

  it('serializes canonical tag predicates as opaque repeated API parameters', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(timeline), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    await getTimeline({
      tagIDs: ['AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA'],
      tagBranchIDs: ['bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb'],
      limit: 12
    }, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/gallery/timeline?tag=aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa&tag_branch=bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb&limit=12'
    );
  });

  it('serializes a typed Boolean expression as opaque expr while retaining global sort', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(timeline), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    const expression = {
      version: 1 as const,
      root: {
        anyOf: [
          { filenameTerms: ['summer lake'] },
          { filenameTerms: ['forest'] }
        ]
      }
    };
    await getTimeline({ expression, sort: 'filename_ascending', limit: 12 }, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      `/api/v1/gallery/timeline?expr=${encodeCatalogExpression(expression)}&sort=filename_ascending&limit=12`
    );
  });

  it('rejects album-scoped Boolean expressions before fetching', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(timeline), { status: 200 }));
    const expression = {
      version: 1 as const,
      root: { anyOf: [{ filenameTerms: ['summer lake'] }, { filenameTerms: ['forest'] }] }
    };
    await expect(getTimeline({ albumID: 'AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA', expression }, fetcher)).rejects.toThrow(
      'Boolean expression cannot be combined with this catalog context.'
    );
    expect(fetcher).not.toHaveBeenCalled();
  });

  it('serializes private favorite and rating predicates as the closed API grammar', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(timeline), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    await getTimeline({ favorite: true, ratingMin: 4, limit: 12 }, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/gallery/timeline?favorite=1&rating_min=4&limit=12'
    );
  });

  it('uses shared filter normalization before sending a request', async () => {
    await expect(getTimeline({ q: 'ab' }, async () => new Response(JSON.stringify(timeline), { status: 200 }))).rejects.toThrow(
      'Each filename term must be between 3 and 64 characters.'
    );
  });

  it('serializes the supported filter contract without exposing any UI-only context label', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify(timeline), { status: 200, headers: { 'Content-Type': 'application/json' } })
    );
    await getTimeline(
      {
        libraryIDs: ['00000000-0000-4000-8000-000000000003'],
        dateBasis: 'import',
        direction: 'oldest',
        after: '2026-01-02T03:04:05Z',
        before: '2026-02-03T04:05:06Z',
        sourceKind: 'nextcloud_dav',
        sourceID: '00000000-0000-4000-8000-000000000004',
        folder: '/Photographs/2026',
        location: 'present',
        limit: 12,
        cursor: 'opaque+'
      },
      fetcher
    );
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/gallery/timeline?library_id=00000000-0000-4000-8000-000000000003&date_basis=import&direction=oldest&after=2026-01-02T03%3A04%3A05Z&before=2026-02-03T04%3A05%3A06Z&source_kind=nextcloud_dav&source_id=00000000-0000-4000-8000-000000000004&folder=%2FPhotographs%2F2026&location=present&limit=12&cursor=opaque%2B'
    );
  });

  it('rejects structurally incomplete catalogue data', async () => {
    const fetcher: Fetcher = async () =>
      new Response(JSON.stringify({ items: [{ asset_id: 'only-one-field' }] }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      });
    await expect(getTimeline({}, fetcher)).rejects.toThrow('invalid timeline');
  });

  it('rejects unknown timeline fields and a missing honest date basis', async () => {
    const unknownField = {
      ...timeline,
      items: [{ ...timeline.items[0], source_root: '/private/source' }]
    };
    const { date_basis: _dateBasis, ...withoutBasis } = timeline.items[0];
    const missingBasis = { ...timeline, items: [withoutBasis] };
    const fetcher: Fetcher = vi
      .fn()
      .mockResolvedValueOnce(new Response(JSON.stringify(unknownField), { status: 200 }))
      .mockResolvedValueOnce(new Response(JSON.stringify(missingBasis), { status: 200 }));
    await expect(getTimeline({}, fetcher)).rejects.toThrow('invalid timeline');
    await expect(getTimeline({}, fetcher)).rejects.toThrow('invalid timeline');
  });

  it('strictly accepts the current v3 derivative negotiation and keeps it optional for legacy items', async () => {
    const advertised = {
      ...timeline,
      items: [
        {
          ...timeline.items[0],
          derivative_negotiation: {
            policy_version: 3,
            catalogue_formats: ['jpeg', 'avif'],
            browsing_formats: ['avif', 'jpeg']
          }
        }
      ]
    };
    await expect(getTimeline({}, async () => new Response(JSON.stringify(advertised), { status: 200 }))).resolves.toEqual(advertised);
  });

  it('decodes a ready historical v2 zoom derivative without exposing it to the v3 contract', async () => {
    const historical = {
      ...timeline,
      items: [{
        ...timeline.items[0],
        derivative_negotiation: {
          policy_version: 2,
          catalogue_formats: ['jpeg'],
          browsing_formats: ['avif', 'jpeg']
        },
        derivatives: [{
          id: 'historical-zoom-avif',
          recipe: 'zoom',
          format: 'avif',
          media_type: 'image/avif',
          width: 4096,
          height: 2731,
          bytes: 999
        }]
      }]
    };
    await expect(getTimeline({}, async () => new Response(JSON.stringify(historical), { status: 200 }))).resolves.toEqual(historical);

    const v3 = {
      ...historical,
      items: [{ ...historical.items[0], derivative_negotiation: { ...historical.items[0].derivative_negotiation, policy_version: 3 } }]
    };
    await expect(getTimeline({}, async () => new Response(JSON.stringify(v3), { status: 200 }))).rejects.toThrow('invalid timeline');
  });

  it('accepts both the legacy item shape and the closed capture-fact projection shapes', () => {
    const legacy = timeline.items[0];
    const exifOffset = {
      ...legacy,
      captured_local: '2026-08-04T13:00:00.125',
      capture_provenance: 'exif_offset'
    };
    const unresolved = {
      ...legacy,
      captured_at: undefined,
      captured_local: '2026-08-04T13:00:00.125',
      capture_provenance: 'exif_local_unresolved',
      date_basis: 'import_fallback'
    };
    const legacyResolved = { ...legacy, capture_provenance: 'legacy_resolved' };
    const userCorrection = {
      ...legacy,
      captured_local: '2026-08-04T13:00:00',
      capture_provenance: 'user_correction',
      capture_precision: 'second',
      capture_offset_minutes: 120
    };

    expect(isTimelineItem(legacy)).toBe(true);
    expect(isTimelineItem(exifOffset)).toBe(true);
    expect(isTimelineItem(unresolved)).toBe(true);
    expect(isTimelineItem(legacyResolved)).toBe(true);
    expect(isTimelineItem(userCorrection)).toBe(true);
  });

  it.each([
    { captured_local: '2026-08-04T13:00:00', capture_provenance: 'not-a-provenance' },
    { captured_local: '2026-08-04T13:00:00' },
    { capture_provenance: 'exif_offset' },
    {
      captured_at: '2026-08-04T11:00:00Z',
      captured_local: '2026-08-04T13:00:00',
      capture_provenance: 'exif_local_unresolved',
      date_basis: 'capture'
    },
    { captured_at: undefined, capture_provenance: 'legacy_resolved' },
    { captured_local: '2026-08-04T13:00:00Z', capture_provenance: 'exif_local_unresolved' },
    { captured_local: '2026-02-30T13:00:00', capture_provenance: 'exif_local_unresolved' },
    { captured_local: '2026-08-04T13:00:00.1234567890', capture_provenance: 'exif_local_unresolved' },
    { captured_local: '2026-08-04T13:00:00', capture_provenance: 'user_correction', capture_offset_minutes: 60 },
    { captured_local: '2026-08-04T13:00:00', capture_provenance: 'user_correction', capture_offset_minutes: 900, captured_at: '2026-08-04T11:00:00Z', date_basis: 'capture' },
    { captured_local: '2026-08-04T13:00:00', capture_provenance: 'exif_timezone_resolved', captured_at: '2026-08-04T11:00:00Z', capture_timezone: '/private/zone' }
  ])('rejects malformed capture-fact item shape %#', (captureFacts) => {
    const candidate = {
      ...timeline.items[0],
      captured_at: undefined,
      date_basis: 'import_fallback',
      ...captureFacts
    };
    expect(isTimelineItem(candidate)).toBe(false);
  });

  it.each([
    {
      policy_version: 4,
      catalogue_formats: ['jpeg'],
      browsing_formats: ['avif']
    },
    {
      policy_version: 3,
      catalogue_formats: ['jpeg', 'jpeg'],
      browsing_formats: ['avif']
    },
    {
      policy_version: 3,
      catalogue_formats: [],
      browsing_formats: ['avif']
    },
    {
      policy_version: 3,
      catalogue_formats: ['jpeg'],
      browsing_formats: ['avif'],
      extra: true
    }
  ])('rejects malformed derivative negotiation %#', async (derivative_negotiation) => {
    const malformed = { ...timeline, items: [{ ...timeline.items[0], derivative_negotiation }] };
    await expect(getTimeline({}, async () => new Response(JSON.stringify(malformed), { status: 200 }))).rejects.toThrow('invalid timeline');
  });

  it('keeps opaque object identities in same-origin paths', () => {
    expect(derivativeURL('id/with slash')).toBe('/api/v1/gallery/derivatives/id%2Fwith%20slash');
    expect(originalURL('asset/with slash')).toBe('/api/v1/gallery/assets/asset%2Fwith%20slash/original');
    expect(originalURL('asset/with slash', 'revision/with slash')).toBe(
      '/api/v1/gallery/assets/asset%2Fwith%20slash/original?revision_id=revision%2Fwith%20slash'
    );
    expect(deepZoomServiceURL('asset/with slash')).toBe('/api/v1/gallery/assets/asset%2Fwith%20slash/deep-zoom');
    expect(deepZoomInfoURL('asset/with slash')).toBe('/api/v1/gallery/assets/asset%2Fwith%20slash/deep-zoom/info.json');
    expect(deepZoomCacheURL('asset/with slash')).toBe('/api/v1/gallery/assets/asset%2Fwith%20slash/deep-zoom/cache');
  });

  it('requests only named policy variants with the in-memory CSRF token', async () => {
    const result = {
      asset_id: 'asset-id',
      revision_id: 'revision-id',
      recipe: 'lightbox',
      created: true,
      items: [{ format: 'jxl', media_type: 'image/jxl', state: 'queued' }]
    };
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify(result), {
        status: 202,
        headers: { 'Content-Type': 'application/json' }
      })
    );

    await expect(requestDerivatives('asset/one', 'lightbox', ['jxl'], 'csrf-token', fetcher)).resolves.toEqual(result);
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/gallery/assets/asset%2Fone/derivatives');
    expect(init).toEqual(
      expect.objectContaining({
        method: 'POST',
        credentials: 'same-origin',
        headers: expect.objectContaining({
          'X-Carlina-Derivative-Negotiation': '3',
          'X-CSRF-Token': 'csrf-token'
        }),
        body: JSON.stringify({ recipe: 'lightbox', formats: ['jxl'] })
      })
    );
  });

  it('marks only advisory adjacent work as a pregenerate request', async () => {
    const result = {
      asset_id: 'asset-id',
      revision_id: 'revision-id',
      recipe: 'lightbox',
      created: false,
      items: [{ format: 'avif', media_type: 'image/avif', state: 'ready', derivative: { id: 'd', recipe: 'lightbox', format: 'avif', media_type: 'image/avif', width: 1200, height: 800, bytes: 1 } }]
    };
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(result), { status: 200 }));

    await requestDerivatives('asset/one', 'lightbox', ['avif'], 'csrf-token', fetcher, { intent: 'pregenerate' });

    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/gallery/assets/asset%2Fone/derivatives');
    expect(init).toEqual(
      expect.objectContaining({
        headers: expect.objectContaining({
          'X-Carlina-Derivative-Negotiation': '3',
          'X-CSRF-Token': 'csrf-token'
        }),
        body: JSON.stringify({ recipe: 'lightbox', formats: ['avif'], intent: 'pregenerate' })
      })
    );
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
      range_supported: true,
      derivative_downloads_state: 'available',
      derivatives: [{
        purpose: 'review_size', recipe: 'lightbox', format: 'avif', media_type: 'image/avif', state: 'ready',
        width: 1440, height: 960, bytes: 1234,
        url: '/api/v1/gallery/derivatives/00000000-0000-4000-8000-000000000003'
      }, {
        purpose: 'screen_size', recipe: 'screen', format: 'jpeg', media_type: 'image/jpeg', state: 'queueable'
      }]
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

  it('rejects duplicate, cross-purpose, stale-ready, and unavailable manifest choices', () => {
    const base = {
      asset_id: '00000000-0000-4000-8000-000000000001', revision_id: '00000000-0000-4000-8000-000000000002',
      filename: 'safe.nef', media_type: 'image/x-nikon-nef', bytes: 1, width: 1, height: 1, range_supported: true,
      derivative_downloads_state: 'available',
      derivatives: [{ purpose: 'review_size', recipe: 'lightbox', format: 'jpeg', media_type: 'image/jpeg', state: 'queueable' }]
    };
    expect(isDownloadManifest(base)).toBe(true);
    expect(isDownloadManifest({ ...base, derivatives: [...base.derivatives, ...base.derivatives] })).toBe(false);
    expect(isDownloadManifest({ ...base, derivatives: [{ ...base.derivatives[0], purpose: 'screen_size' }] })).toBe(false);
    expect(isDownloadManifest({ ...base, derivatives: [{ ...base.derivatives[0], state: 'ready' }] })).toBe(false);
    expect(isDownloadManifest({ ...base, derivatives: [] })).toBe(false);
    expect(isDownloadManifest({ ...base, derivative_downloads_state: 'unavailable', derivatives: base.derivatives })).toBe(false);
  });

  it('rejects a manifest that does not bind to the visible current revision', async () => {
    const assetID = '00000000-0000-4000-8000-000000000001';
    const payload = {
      asset_id: assetID, revision_id: '00000000-0000-4000-8000-000000000002', filename: 'safe.jpg', media_type: 'image/jpeg',
      bytes: 1, width: 1, height: 1, range_supported: true, derivative_downloads_state: 'unavailable', derivatives: []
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
