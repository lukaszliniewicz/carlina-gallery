import { APIError } from './auth';
import { normalizeMapBounds, type RawMapBounds } from './maps';
import {
  isTimelinePage,
  type Fetcher,
  type TimelinePage,
  type TimelineQuery
} from './gallery';

/**
 * The only browser-visible identity of a Places result. It is intentionally
 * lowercase so URL state has one canonical spelling and never carries the
 * private selector details used to create it.
 */
export type PlacesResultID = string;

/** A frozen result accepts pagination only; its selector and sort are sealed. */
export type PlacesResultTimelineQuery = Pick<TimelineQuery, 'limit' | 'cursor'>;

const PLACES_RESULT_ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

export function normalizePlacesResultID(value: unknown): PlacesResultID | undefined {
  if (typeof value !== 'string' || value !== value.trim()) return undefined;
  const normalized = value.toLowerCase();
  return PLACES_RESULT_ID.test(normalized) ? normalized : undefined;
}

export async function createPlacesResult(
  filterToken: string,
  bounds: RawMapBounds,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<PlacesResultID> {
  const token = filterToken.trim();
  if (!token || token.length > 2048) throw new APIError('Places could not open this map area.', 400, 'places_result_unavailable');
  const normalizedBounds = normalizeMapBounds(bounds);
  const controller = withTimeout(signal, 10_000);
  try {
    const response = await fetcher('/api/v1/places/results', {
      method: 'POST',
      headers: {
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-CSRF-Token': csrfToken,
        'X-Carlina-Map-Filter': token
      },
      credentials: 'same-origin',
      cache: 'no-store',
      body: JSON.stringify({
        kind: 'viewport',
        bbox: [normalizedBounds.west, normalizedBounds.south, normalizedBounds.east, normalizedBounds.north]
      }),
      signal: controller.signal
    });
    const payload: unknown = await readJSON(response);
    if (!response.ok) throw new APIError('Places could not open this map area.', response.status, 'places_result_unavailable');
    const resultID = isPlacesResultCreation(payload) ? normalizePlacesResultID(payload.result_id) : undefined;
    if (!resultID) throw new APIError('Places returned an invalid map result.', 200, 'invalid_places_result');
    return resultID;
  } catch (error) {
    if (error instanceof APIError) throw error;
    throw new APIError('Places could not open this map area.', 0, 'places_result_unavailable');
  } finally {
    controller.dispose();
  }
}

export async function getPlacesResultTimeline(
  resultID: PlacesResultID,
  query: PlacesResultTimelineQuery = {},
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<TimelinePage> {
  const normalizedID = normalizePlacesResultID(resultID);
  if (!normalizedID) throw new APIError('This map result is unavailable.', 400, 'places_result_unavailable');
  const parameters = new URLSearchParams();
  if (query.limit) parameters.set('limit', String(query.limit));
  if (query.cursor) parameters.set('cursor', query.cursor);

  const controller = withTimeout(signal, 15_000);
  try {
    const suffix = parameters.size ? `?${parameters}` : '';
    const response = await fetcher(`/api/v1/places/results/${encodeURIComponent(normalizedID)}${suffix}`, {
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
    if (!response.ok) throw new APIError('This map result is unavailable.', response.status, 'places_result_unavailable');
    if (!isTimelinePage(payload, true)) throw new APIError('Places returned an invalid Timeline.', 200, 'invalid_places_result');
    return payload;
  } catch (error) {
    if (error instanceof APIError) throw error;
    throw new APIError('This map result is unavailable.', 0, 'places_result_unavailable');
  } finally {
    controller.dispose();
  }
}

export function isPlacesResultCreation(value: unknown): value is { result_id: string } {
  return isRecord(value) &&
    Object.keys(value).length === 1 &&
    typeof value.result_id === 'string' &&
    value.result_id === value.result_id.toLowerCase() &&
    PLACES_RESULT_ID.test(value.result_id);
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
