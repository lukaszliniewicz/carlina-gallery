import { APIError } from './auth';
import { encodeCatalogExpression, normalizeAlbumID, normalizeCatalogFilter, type CatalogFilter } from './catalog-query';
import { isTimelineItem, type TimelineItem } from './gallery';

export type FolderSource = {
  source_id: string;
  kind: 'nextcloud_dav' | 'local_readonly';
  label: string;
  library_id: string;
  library_name: string;
  photo_count: number;
};

export type FolderBreadcrumb = {
  name: string;
  path: string;
};

export type FolderEntry =
  | { kind: 'folder'; name: string; path: string; photo_count: number }
  | { kind: 'photo'; name: string; path: string; item: TimelineItem };

export type FolderPage = {
  sources: FolderSource[];
  source?: FolderSource;
  path: string;
  /** Left out for the list of sources, and for a folder which the last scan has not found. */
  folder_id?: string;
  breadcrumbs: FolderBreadcrumb[];
  entries: FolderEntry[];
  next_cursor?: string;
};

export type FolderQuery = {
  libraryIDs?: string[];
  /** Opaque authorization-scoped album predicate; never a response field. */
  albumID?: string;
  expression?: CatalogFilter['expression'];
  text?: CatalogFilter['text'];
  q?: CatalogFilter['q'];
  captureAfter?: CatalogFilter['captureAfter'];
  captureBefore?: CatalogFilter['captureBefore'];
  tagIDs?: CatalogFilter['tagIDs'];
  tagBranchIDs?: CatalogFilter['tagBranchIDs'];
  analysisTagIDs?: string[];
  analysisTagBranchIDs?: string[];
  favorite?: CatalogFilter['favorite'];
  ratingMin?: CatalogFilter['ratingMin'];
  libraryFavorite?: CatalogFilter['libraryFavorite'];
  libraryRatingMin?: CatalogFilter['libraryRatingMin'];
  sourceID?: string;
  path?: string;
  limit?: number;
  cursor?: string;
};

export type Fetcher = (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;

export async function getFolders(
  query: FolderQuery = {},
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<FolderPage> {
  const normalizedFilter = normalizeCatalogFilter({
    text: query.text,
    q: query.q,
    captureAfter: query.captureAfter,
    captureBefore: query.captureBefore,
    tagIDs: query.tagIDs,
    tagBranchIDs: query.tagBranchIDs,
    analysisTagIDs: query.analysisTagIDs,
    analysisTagBranchIDs: query.analysisTagBranchIDs,
    favorite: query.favorite,
    ratingMin: query.ratingMin,
    libraryFavorite: query.libraryFavorite,
    libraryRatingMin: query.libraryRatingMin,
    expression: query.expression
  });
  if ('error' in normalizedFilter) throw new Error(normalizedFilter.error);
  const albumID = query.albumID === undefined ? undefined : normalizeAlbumID(query.albumID);
  if (query.albumID !== undefined && !albumID) throw new Error('Album identity must be a valid UUID.');
  if (albumID && normalizedFilter.filter.expression) {
    throw new Error('Boolean expression cannot be combined with this catalog context.');
  }
  const parameters = new URLSearchParams();
  for (const libraryID of query.libraryIDs ?? []) parameters.append('library_id', libraryID);
  if (albumID) parameters.set('album', albumID);
  if (normalizedFilter.filter.expression) parameters.set('expr', encodeCatalogExpression(normalizedFilter.filter.expression));
  if (normalizedFilter.filter.text) parameters.set('text', normalizedFilter.filter.text);
  if (normalizedFilter.filter.q) parameters.set('q', normalizedFilter.filter.q);
  if (normalizedFilter.filter.captureAfter) parameters.set('capture_after', normalizedFilter.filter.captureAfter);
  if (normalizedFilter.filter.captureBefore) parameters.set('capture_before', normalizedFilter.filter.captureBefore);
  if (normalizedFilter.filter.tagIDs?.length) parameters.set('tag', normalizedFilter.filter.tagIDs.join(','));
  if (normalizedFilter.filter.tagBranchIDs?.length) parameters.set('tag_branch', normalizedFilter.filter.tagBranchIDs.join(','));
  if (normalizedFilter.filter.analysisTagIDs?.length) parameters.set('analysis_tag', normalizedFilter.filter.analysisTagIDs.join(','));
  if (normalizedFilter.filter.analysisTagBranchIDs?.length) parameters.set('analysis_tag_branch', normalizedFilter.filter.analysisTagBranchIDs.join(','));
  if (normalizedFilter.filter.favorite) parameters.set('favorite', '1');
  if (normalizedFilter.filter.ratingMin) parameters.set('rating_min', String(normalizedFilter.filter.ratingMin));
  if (normalizedFilter.filter.libraryFavorite) parameters.set('library_favorite', '1');
  if (normalizedFilter.filter.libraryRatingMin) parameters.set('library_rating_min', String(normalizedFilter.filter.libraryRatingMin));
  if (query.sourceID) parameters.set('source_id', query.sourceID);
  if (query.path) parameters.set('path', query.path);
  if (query.limit) parameters.set('limit', String(query.limit));
  if (query.cursor) parameters.set('cursor', query.cursor);

  const controller = new AbortController();
  const abortFromCaller = () => controller.abort();
  signal?.addEventListener('abort', abortFromCaller, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = globalThis.setTimeout(() => controller.abort(), 15_000);
  try {
    const suffix = parameters.size ? `?${parameters}` : '';
    const response = await fetcher(`/api/v1/gallery/folders${suffix}`, {
      headers: {
        Accept: 'application/json'
      },
      credentials: 'same-origin',
      signal: controller.signal
    });
    if (!response.ok) throw apiError(response.status, await response.json().catch(() => undefined));
    const payload: unknown = await response.json();
    if (!isFolderPage(payload)) throw new Error('The gallery returned an invalid folders page.');
    return payload;
  } finally {
    globalThis.clearTimeout(timeout);
    signal?.removeEventListener('abort', abortFromCaller);
  }
}

function isFolderPage(value: unknown): value is FolderPage {
  if (!hasExactKeys(value, ['sources', 'path', 'breadcrumbs', 'entries'], ['source', 'folder_id', 'next_cursor'])) {
    return false;
  }
  const sources = value.sources;
  const path = value.path;
  const breadcrumbs = value.breadcrumbs;
  const entries = value.entries;
  if (
    !Array.isArray(sources) ||
    !isCanonicalPath(path) ||
    !Array.isArray(breadcrumbs) ||
    !Array.isArray(entries) ||
    (value.source !== undefined && !isFolderSource(value.source)) ||
    (value.folder_id !== undefined && !isUUID(value.folder_id)) ||
    (value.next_cursor !== undefined && !isOpaqueString(value.next_cursor))
  ) {
    return false;
  }
  if (!sources.every(isFolderSource)) return false;

  if (!Object.hasOwn(value, 'source')) {
    return path === '/' && breadcrumbs.length === 0 && entries.length === 0;
  }

  return (
    sources.length === 0 &&
    isFolderSource(value.source) &&
    hasConsistentBreadcrumbs(breadcrumbs, path) &&
    entries.every((entry) => isFolderEntry(entry, path))
  );
}

function isFolderSource(value: unknown): value is FolderSource {
  return (
    hasExactKeys(value, ['source_id', 'kind', 'label', 'library_id', 'library_name', 'photo_count']) &&
    isUUID(value.source_id) &&
    (value.kind === 'nextcloud_dav' || value.kind === 'local_readonly') &&
    isGenericSourceLabel(value.label, value.kind) &&
    isUUID(value.library_id) &&
    isDisplayText(value.library_name) &&
    isNonnegativeSafeInteger(value.photo_count)
  );
}

function hasConsistentBreadcrumbs(value: unknown[], pagePath: string): value is FolderBreadcrumb[] {
  const segments = pagePath === '/' ? [] : pagePath.slice(1).split('/');
  return (
    value.length === segments.length &&
    value.every((breadcrumb, index) => {
      const expectedPath = `/${segments.slice(0, index + 1).join('/')}`;
      return (
        hasExactKeys(breadcrumb, ['name', 'path']) &&
        breadcrumb.name === segments[index] &&
        breadcrumb.path === expectedPath &&
        isSafeEntryName(breadcrumb.name) &&
        isCanonicalPath(breadcrumb.path)
      );
    })
  );
}

function isFolderEntry(value: unknown, pagePath: string): value is FolderEntry {
  if (!isRecord(value) || typeof value.kind !== 'string') return false;
  if (value.kind === 'folder') {
    return (
      hasExactKeys(value, ['kind', 'name', 'path', 'photo_count']) &&
      isSafeEntryName(value.name) &&
      isCanonicalPath(value.path) &&
      isImmediateChildPath(value.path, pagePath) &&
      isNonnegativeSafeInteger(value.photo_count)
    );
  }
  return (
    value.kind === 'photo' &&
    hasExactKeys(value, ['kind', 'name', 'path', 'item']) &&
    isSafeEntryName(value.name) &&
    isCanonicalPath(value.path) &&
    isImmediateChildPath(value.path, pagePath) &&
    isTimelineItem(value.item)
  );
}

function hasExactKeys(
  value: unknown,
  required: string[],
  optional: string[] = []
): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const keys = Object.keys(value);
  return (
    required.every((field) => Object.hasOwn(value, field)) &&
    keys.every((field) => required.includes(field) || optional.includes(field))
  );
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isOpaqueString(value: unknown): value is string {
  return isDisplayText(value) && value.length <= 512;
}

function isDisplayText(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 512 && !/[\u0000-\u001f\u007f]/.test(value);
}

function isGenericSourceLabel(value: unknown, kind: FolderSource['kind']): value is string {
  const prefix = kind === 'nextcloud_dav' ? 'Nextcloud source' : 'Local source';
  return typeof value === 'string' && new RegExp(`^${prefix} [1-9][0-9]*$`).test(value);
}

function isSafeEntryName(value: unknown): value is string {
  return isDisplayText(value) && value.normalize('NFC') === value && !/[\\/]/.test(value) && value !== '.' && value !== '..';
}

function isCanonicalPath(value: unknown): value is string {
  if (typeof value !== 'string' || value.length === 0 || value.length > 4096 || !value.startsWith('/')) return false;
  if (value === '/') return true;
  if (value.normalize('NFC') !== value || value.endsWith('/') || value.includes('\\') || /[\u0000-\u001f\u007f]/.test(value)) return false;
  return value.slice(1).split('/').every((segment) => segment.length > 0 && segment !== '.' && segment !== '..');
}

function isImmediateChildPath(path: string, parentPath: string): boolean {
  const prefix = parentPath === '/' ? '/' : `${parentPath}/`;
  if (!path.startsWith(prefix)) return false;
  const child = path.slice(prefix.length);
  return child.length > 0 && !child.includes('/');
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(value);
}

function isNonnegativeSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function apiError(status: number, payload: unknown): APIError {
  if (isRecord(payload) && isRecord(payload.error)) {
    const code = typeof payload.error.code === 'string' ? payload.error.code : 'request_failed';
    const message = typeof payload.error.message === 'string' ? payload.error.message : 'The request failed.';
    return new APIError(message, status, code);
  }
  return new APIError('The request failed.', status, 'request_failed');
}
