import { APIError } from './auth';
import { isTimelinePage, type Fetcher, type TimelinePage } from './gallery';
import { normalizeSearchResultID } from './catalog-query';

export { normalizeSearchResultID } from './catalog-query';

/**
 * The only browser-visible identity of a Search result. The query and any
 * server-side ranking details stay in the short-lived, authorization-bound
 * result scope.
 */
export type SearchResultID = string;

export type SearchResultTimelineQuery = {
  limit?: number;
  cursor?: string;
};

/** Preserve the server's frozen relevance order as one presentation group. */
export function groupSearchResultItems<T>(items: readonly T[]): Array<{ key: string; label: string; items: T[] }> {
  return [{ key: 'search-relevance', label: 'Relevance', items: [...items] }];
}

const SEARCH_RESULT_ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const MAX_QUERY_CODE_POINTS = 256;
const MAX_QUERY_BYTES = 1024;
const MAX_LIBRARY_IDS = 64;

export async function createSearchResult(
  query: string,
  libraryIDs: string[] | undefined,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<SearchResultID> {
  const normalizedQuery = normalizeSearchQuery(query);
  if (!normalizedQuery) throw new APIError('Search could not be opened.', 400, 'search_result_unavailable');
  const normalizedLibraries = normalizeLibraryIDs(libraryIDs);
  if (libraryIDs !== undefined && !normalizedLibraries) {
    throw new APIError('Search could not be opened.', 400, 'search_result_unavailable');
  }
  const controller = withTimeout(signal, 10_000);
  try {
    const body = {
      query: normalizedQuery,
      ...(normalizedLibraries?.length ? { library_ids: normalizedLibraries } : {})
    };
    const response = await fetcher('/api/v1/search/results', {
      method: 'POST',
      headers: {
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-CSRF-Token': csrfToken
      },
      credentials: 'same-origin',
      cache: 'no-store',
      body: JSON.stringify(body),
      signal: controller.signal
    });
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw new APIError('Search could not be opened.', response.status, 'search_result_unavailable');
    const resultID = isSearchResultCreation(payload) ? normalizeSearchResultID(payload.result_id) : undefined;
    if (!resultID) throw new APIError('Search returned an invalid result.', 200, 'invalid_search_result');
    return resultID;
  } catch (error) {
    if (error instanceof APIError) throw error;
    throw new APIError('Search could not be opened.', 0, 'search_result_unavailable');
  } finally {
    controller.dispose();
  }
}

export async function getSearchResultTimeline(
  resultID: SearchResultID,
  query: SearchResultTimelineQuery = {},
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<TimelinePage> {
  const normalizedID = normalizeSearchResultID(resultID);
  if (!normalizedID) throw new APIError('This search result is unavailable.', 400, 'search_result_unavailable');
  if (query.limit !== undefined && (!Number.isInteger(query.limit) || query.limit < 1 || query.limit > 200)) {
    throw new APIError('This search result is unavailable.', 400, 'search_result_unavailable');
  }
  if (query.cursor !== undefined && (typeof query.cursor !== 'string' || query.cursor.length > 4096)) {
    throw new APIError('This search result is unavailable.', 400, 'search_result_unavailable');
  }
  const parameters = new URLSearchParams();
  if (query.limit) parameters.set('limit', String(query.limit));
  if (query.cursor) parameters.set('cursor', query.cursor);
  const controller = withTimeout(signal, 15_000);
  try {
    const suffix = parameters.size ? `?${parameters}` : '';
    const response = await fetcher(`/api/v1/search/results/${encodeURIComponent(normalizedID)}${suffix}`, {
      headers: {
        Accept: 'application/json',
        'X-Carlina-Derivative-Negotiation': '3',
        'X-Carlina-Capture-Facts': '3'
      },
      credentials: 'same-origin',
      cache: 'no-store',
      signal: controller.signal
    });
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw new APIError('This search result is unavailable.', response.status, 'search_result_unavailable');
    if (!isTimelinePage(payload)) throw new APIError('Search returned an invalid Timeline.', 200, 'invalid_search_result');
    return payload;
  } catch (error) {
    if (error instanceof APIError) throw error;
    throw new APIError('This search result is unavailable.', 0, 'search_result_unavailable');
  } finally {
    controller.dispose();
  }
}

export function normalizeSearchQuery(value: unknown): string | undefined {
  if (typeof value !== 'string') return undefined;
  if ([...value].some((character) => isControlCharacter(character))) return undefined;
  const normalized = value.normalize('NFC').trim().replace(/\s+/gu, ' ');
  if (!normalized || [...normalized].length > MAX_QUERY_CODE_POINTS || new TextEncoder().encode(normalized).byteLength > MAX_QUERY_BYTES) return undefined;
  return normalized;
}

export function isSearchResultCreation(value: unknown): value is { result_id: string } {
  return isRecord(value) &&
    Object.keys(value).length === 1 &&
    typeof value.result_id === 'string' &&
    value.result_id === value.result_id.toLowerCase() &&
    SEARCH_RESULT_ID.test(value.result_id);
}

function normalizeLibraryIDs(values: string[] | undefined): string[] | undefined | null {
  if (values === undefined) return undefined;
  if (!Array.isArray(values) || values.length > MAX_LIBRARY_IDS) return null;
  const normalized = new Set<string>();
  for (const value of values) {
    if (typeof value !== 'string' || !SEARCH_RESULT_ID.test(value)) return null;
    normalized.add(value.toLowerCase());
  }
  return [...normalized].sort();
}

function withTimeout(signal: AbortSignal | undefined, timeoutMS: number) {
  const controller = new AbortController();
  const abort = () => controller.abort();
  signal?.addEventListener('abort', abort, { once: true });
  if (signal?.aborted) controller.abort();
  const timer = globalThis.setTimeout(() => controller.abort(), timeoutMS);
  return {
    signal: controller.signal,
    dispose: () => {
      globalThis.clearTimeout(timer);
      signal?.removeEventListener('abort', abort);
    }
  };
}

async function readJSON(response: Response): Promise<unknown> {
  try {
    return await response.json();
  } catch {
    return null;
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isControlCharacter(value: string): boolean {
  const codePoint = value.codePointAt(0) ?? 0;
  return (codePoint >= 0 && codePoint <= 0x1f) || (codePoint >= 0x7f && codePoint <= 0x9f);
}
