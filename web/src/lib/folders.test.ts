import { describe, expect, it, vi } from 'vitest';

import { getFolders, type Fetcher } from './folders';
import { encodeCatalogExpression } from './catalog-query';

const source = {
  source_id: '79f91d55-2a58-4f3d-b2d2-a15d4c693a0c',
  kind: 'nextcloud_dav',
  label: 'Nextcloud source 1',
  library_id: '3f4ec2e2-8b9c-43a7-ae24-8af49db90d74',
  library_name: 'Carlina',
  photo_count: 3
};

const photoEntry = {
  kind: 'photo',
  name: 'sea.jpg',
  path: '/Summer 2026/sea.jpg',
  item: {
    asset_id: '6353b840-c56f-4ef6-a1f6-7e344c31baaf',
    revision_id: 'e5ddb196-8d00-4e0d-9db6-41ccae4d8314',
    library_id: '3f4ec2e2-8b9c-43a7-ae24-8af49db90d74',
    library_name: 'Carlina',
    filename: 'sea.jpg',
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
        format: 'jpeg',
        media_type: 'image/jpeg',
        width: 768,
        height: 512,
        bytes: 12345
      }
    ]
  }
};

const page = {
  sources: [],
  source,
  path: '/Summer 2026',
  breadcrumbs: [{ name: 'Summer 2026', path: '/Summer 2026' }],
  entries: [
    { kind: 'folder', name: 'Beach', path: '/Summer 2026/Beach', photo_count: 1 },
    photoEntry
  ],
  next_cursor: 'next-page'
};

const sourceRoot = { sources: [source], path: '/', breadcrumbs: [], entries: [] };

function response(payload: unknown) {
  return new Response(JSON.stringify(payload), {
    status: 200,
    headers: { 'Content-Type': 'application/json' }
  });
}

describe('folders API client', () => {
  it('retains generated tag predicates when browsing a source folder', async () => {
    const node = '00000000-0000-4000-8000-000000000101';
    const fetcher: Fetcher = vi.fn(async () => response(page));
    await getFolders({ analysisTagIDs: [node], analysisTagBranchIDs: ['00000000-0000-4000-8000-000000000102'], sourceID: source.source_id, path: '/Synthetic' }, fetcher);
    const url = new URL(String(vi.mocked(fetcher).mock.calls[0][0]), 'http://localhost');
    expect(url.searchParams.get('analysis_tag')).toBe(node);
    expect(url.searchParams.get('analysis_tag_branch')).toBe('00000000-0000-4000-8000-000000000102');
    expect(url.searchParams.get('path')).toBe('/Synthetic');
  });
  it('preserves published text when browsing a source folder', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(page));
    await getFolders({ text: 'garden', q: 'photo', sourceID: source.source_id, path: '/Summer 2026', limit: 12 }, fetcher);
    const url = new URL(String(vi.mocked(fetcher).mock.calls[0][0]), 'http://localhost');
    expect(url.searchParams.get('text')).toBe('garden');
    expect(url.searchParams.get('q')).toBe('photo');
    expect(url.searchParams.get('path')).toBe('/Summer 2026');
  });

  it('serializes shared effective filters without source/path leakage', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(page));
    await getFolders({
      q: 'summer sea',
      captureAfter: '2026-01-02T03:04:05.000Z',
      captureBefore: '2026-02-03T04:05:06.000Z',
      limit: 12
    }, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/gallery/folders?q=summer+sea&capture_after=2026-01-02T03%3A04%3A05.000Z&capture_before=2026-02-03T04%3A05%3A06.000Z&limit=12'
    );
  });

  it('serializes the same opaque album predicate as Timeline and rejects malformed IDs', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(page));
    await getFolders({ albumID: 'AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA', limit: 12 }, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/gallery/folders?album=aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa&limit=12'
    );
    await expect(getFolders({ albumID: 'not-an-album' }, fetcher)).rejects.toThrow('Album identity must be a valid UUID.');
  });

  it('shares opaque tag predicates with Timeline without leaking library or folder context', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(page));
    await getFolders({
      tagIDs: ['AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA'],
      tagBranchIDs: ['bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb'],
      limit: 12
    }, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/gallery/folders?tag=aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa&tag_branch=bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb&limit=12'
    );
  });

  it('serializes the same typed Boolean expression as Timeline', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(page));
    const expression = {
      version: 1 as const,
      root: {
        anyOf: [
          { filenameTerms: ['summer lake'] },
          { filenameTerms: ['forest'] }
        ]
      }
    };
    await getFolders({ expression, limit: 12 }, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      `/api/v1/gallery/folders?expr=${encodeCatalogExpression(expression)}&limit=12`
    );
  });

  it('rejects album-scoped Boolean expressions before fetching', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(page));
    const expression = {
      version: 1 as const,
      root: { anyOf: [{ filenameTerms: ['summer lake'] }, { filenameTerms: ['forest'] }] }
    };
    await expect(getFolders({ albumID: 'AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA', expression }, fetcher)).rejects.toThrow(
      'Boolean expression cannot be combined with this catalog context.'
    );
    expect(fetcher).not.toHaveBeenCalled();
  });

  it('serializes private favorite and rating predicates without adding private URL scope', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(page));
    await getFolders({ favorite: true, ratingMin: 5, limit: 12 }, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/gallery/folders?favorite=1&rating_min=5&limit=12'
    );
  });

  it('serializes library favorite and rating predicates with distinct URL keys', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(page));
    await getFolders({ libraryFavorite: true, libraryRatingMin: 3, limit: 12 }, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/gallery/folders?library_favorite=1&library_rating_min=3&limit=12'
    );
  });

  it('uses shared filter normalization before sending a request', async () => {
    await expect(getFolders({ q: 'ab' }, async () => response(page))).rejects.toThrow(
      'Each filename term must be between 3 and 64 characters.'
    );
  });

  it('encodes authorized library scopes, source-relative paths, and cursors', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(page));

    await expect(
      getFolders(
        {
          libraryIDs: ['library one', 'library/two'],
          sourceID: 'source/one',
          path: '/Summer 2026/Beach',
          limit: 40,
          cursor: 'cursor+'
        },
        fetcher
      )
    ).resolves.toEqual(page);

    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe(
      '/api/v1/gallery/folders?library_id=library+one&library_id=library%2Ftwo&source_id=source%2Fone&path=%2FSummer+2026%2FBeach&limit=40&cursor=cursor%2B'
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

  it('accepts the empty root projection', async () => {
    const emptyRoot = { sources: [], path: '/', breadcrumbs: [], entries: [] };
    await expect(getFolders({}, async () => response(emptyRoot))).resolves.toEqual(emptyRoot);
  });

  it('accepts an authorized, paginated virtual source root', async () => {
    const paginatedRoot = { ...sourceRoot, next_cursor: 'next-page' };
    await expect(getFolders({}, async () => response(paginatedRoot))).resolves.toEqual(paginatedRoot);
  });

  it('accepts each backend generic source label', async () => {
    const localRoot = {
      ...sourceRoot,
      sources: [
        {
          ...source,
          source_id: '9ebd5af0-d8f3-4f18-9d7a-8c42e0e44b8c',
          kind: 'local_readonly',
          label: 'Local source 2'
        }
      ]
    };
    await expect(getFolders({}, async () => response(localRoot))).resolves.toEqual(localRoot);
  });

  it('accepts an unresolved camera wall timestamp on a folder photograph', async () => {
    const unresolved = {
      ...page,
      entries: [{
        ...photoEntry,
        item: {
          ...photoEntry.item,
          captured_at: undefined,
          captured_local: '2026-08-04T11:00:00.125',
          capture_provenance: 'exif_local_unresolved',
          date_basis: 'import_fallback'
        }
      }]
    };
    await expect(getFolders({}, async () => response(unresolved))).resolves.toEqual(unresolved);
  });

  it('decodes a ready historical v2 zoom derivative in a folder photograph', async () => {
    const historical = {
      ...page,
      entries: [{
        ...photoEntry,
        item: {
          ...photoEntry.item,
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
        }
      }]
    };
    await expect(getFolders({}, async () => response(historical))).resolves.toEqual(historical);
  });

  it.each([
    [
      'raw source account data',
      {
        ...sourceRoot,
        sources: [{ ...source, connector_account_id: 'account-id' }]
      }
    ],
    ['raw source root data', { ...page, source: { ...source, root_path: '/srv/photos' } }],
    ['a traversal page path', { ...page, path: '/Summer/../private' }],
    ['a noncanonical breadcrumb path', { ...page, breadcrumbs: [{ name: 'Summer', path: '/Summer/' }] }],
    ['a photo with an unexpected raw object key', { ...page, entries: [{ ...photoEntry, item: { ...photoEntry.item, object_key: 'private/raw' } }] }],
    ['a source label that is not a generic projection', { ...page, source: { ...source, label: 'Family archive' } }],
    ['an invalid derivative media type', { ...page, entries: [{ ...photoEntry, item: { ...photoEntry.item, derivatives: [{ ...photoEntry.item.derivatives[0]!, media_type: 'image/avif' }] } }] }],
    ['a virtual source root with a selected source', { ...sourceRoot, source }],
    ['a virtual source root with entries', { ...sourceRoot, entries: [photoEntry] }],
    ['a source folder page that repeats sources', { ...page, sources: [source] }],
    ['a source folder page without its source', { sources: [], path: '/Summer 2026', breadcrumbs: page.breadcrumbs, entries: page.entries }],
    ['a source with a non-UUID identifier', { ...page, source: { ...source, source_id: 'source-id' } }],
    ['a source with a non-UUID library identifier', { ...page, source: { ...source, library_id: 'library-id' } }],
    ['a photograph with a non-UUID asset identifier', { ...page, entries: [{ ...photoEntry, item: { ...photoEntry.item, asset_id: 'asset-id' } }] }],
    ['a photograph with a non-UUID revision identifier', { ...page, entries: [{ ...photoEntry, item: { ...photoEntry.item, revision_id: 'revision-id' } }] }],
    ['a photograph with a non-UUID library identifier', { ...page, entries: [{ ...photoEntry, item: { ...photoEntry.item, library_id: 'library-id' } }] }],
    ['a decomposed Unicode page path', { ...page, path: '/Cafe\u0301', breadcrumbs: [{ name: 'Cafe\u0301', path: '/Cafe\u0301' }] }],
    ['a decomposed Unicode entry name', { ...page, entries: [{ ...photoEntry, name: 'Cafe\u0301.jpg' }] }],
    ['breadcrumbs that do not describe the page path', { ...page, breadcrumbs: [{ name: 'Other', path: '/Other' }] }],
    ['a nested entry rather than an immediate child', { ...page, entries: [{ ...photoEntry, path: '/Summer 2026/Beach/sea.jpg' }] }]
  ])('rejects %s', async (_name, malformed) => {
    await expect(getFolders({}, async () => response(malformed))).rejects.toThrow('invalid folders page');
  });
});
