import { APIError, type Fetcher } from './auth';
import type { DerivativeFormat, GalleryDerivative, TimelineItem } from './gallery';

export type ReviewPregenerateTarget = {
  item: TimelineItem;
  recipe: Extract<GalleryDerivative['recipe'], 'lightbox' | 'screen'>;
  format: DerivativeFormat;
  key: string;
};

export type ReviewPregenerationTarget = {
  asset_id: string;
  revision_id: string;
  recipe: 'lightbox';
  format: DerivativeFormat;
};

export type ReviewPregenerationRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
};

const reviewPregenerationPath = '/api/v1/review/pregeneration';

// A v3 item explicitly authorizes one ordered browsing format. We use only
// its first value, rather than reproducing the historic v1 fanout. The current
// v3 contract exposes lightbox as the adjacent-review rendition; there is no
// client-side inference that would silently downgrade it to screen.
export function selectAdjacentReviewPregenerates(
  items: readonly TimelineItem[],
  selectedIndex: number
): ReviewPregenerateTarget[] {
  if (!Number.isInteger(selectedIndex) || selectedIndex < 0 || selectedIndex >= items.length) return [];

  const targets: ReviewPregenerateTarget[] = [];
  for (const index of [selectedIndex - 1, selectedIndex + 1, selectedIndex + 2]) {
    const item = items[index];
    if (!item || item.derivative_negotiation?.policy_version !== 3) continue;
    const format = item.derivative_negotiation.browsing_formats[0];
    if (!format || hasReadyExactRendition(item, 'lightbox', format)) continue;
    targets.push({
      item,
      recipe: 'lightbox',
      format,
      key: reviewPregenerateKey(item, 'lightbox', format)
    });
  }
  return targets;
}

export function reviewPregenerationItems(
  targets: readonly ReviewPregenerateTarget[]
): ReviewPregenerationTarget[] {
  return targets.map(({ item, format }) => ({
    asset_id: item.asset_id,
    revision_id: item.revision_id,
    recipe: 'lightbox',
    format
  }));
}

export async function updateReviewPregeneration(
  generation: number,
  targets: readonly ReviewPregenerationTarget[],
  csrfToken: string,
  options: ReviewPregenerationRequestOptions = {}
): Promise<void> {
  if (!isPositiveSafeInteger(generation) || !isReviewPregenerationTargets(targets) || targets.length > 3) {
    throw new APIError('The Review preparation request is invalid.', 400, 'invalid_review_pregeneration_input');
  }
  await requestNoContent(options.fetcher ?? fetch, reviewPregenerationPath, {
    method: 'PUT',
    cache: 'no-store',
    signal: options.signal,
    headers: {
      'Content-Type': 'application/json',
      'X-CSRF-Token': csrfToken
    },
    body: JSON.stringify({ generation, targets })
  });
}

export async function clearReviewPregeneration(
  generation: number,
  csrfToken: string,
  options: ReviewPregenerationRequestOptions = {}
): Promise<void> {
  if (!isPositiveSafeInteger(generation)) {
    throw new APIError('The Review preparation generation is invalid.', 400, 'invalid_review_pregeneration_input');
  }
  await requestNoContent(options.fetcher ?? fetch, reviewPregenerationPath, {
    method: 'DELETE',
    cache: 'no-store',
    signal: options.signal,
    headers: {
      'Content-Type': 'application/json',
      'X-CSRF-Token': csrfToken
    },
    body: JSON.stringify({ generation, targets: [] })
  });
}

export function reviewPregenerateKey(
  item: Pick<TimelineItem, 'asset_id' | 'revision_id'>,
  recipe: Extract<GalleryDerivative['recipe'], 'lightbox' | 'screen'>,
  format: DerivativeFormat
): string {
  return `${item.asset_id}\u0000${item.revision_id}\u0000${recipe}\u0000${format}`;
}

function hasReadyExactRendition(
  item: Pick<TimelineItem, 'derivatives'>,
  recipe: GalleryDerivative['recipe'],
  format: DerivativeFormat
): boolean {
  return item.derivatives.some((derivative) => derivative.recipe === recipe && derivative.format === format);
}

function isReviewPregenerationTargets(value: unknown): value is readonly ReviewPregenerationTarget[] {
  return Array.isArray(value) && value.length <= 3 && value.every(isReviewPregenerationTarget);
}

function isReviewPregenerationTarget(value: unknown): value is ReviewPregenerationTarget {
  if (!isRecord(value) || !hasExactKeys(value, ['asset_id', 'revision_id', 'recipe', 'format'])) return false;
  return isUUID(value.asset_id) && isUUID(value.revision_id) && value.recipe === 'lightbox' &&
    (value.format === 'jxl' || value.format === 'avif' || value.format === 'jpeg');
}

function isPositiveSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 1;
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(value);
}

function hasExactKeys(value: unknown, required: readonly string[], optional: readonly string[] = []): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const keys = Object.keys(value);
  return required.every((key) => Object.hasOwn(value, key)) && keys.every((key) => required.includes(key) || optional.includes(key));
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

async function requestNoContent(
  fetcher: Fetcher,
  input: RequestInfo | URL,
  init: RequestInit
): Promise<void> {
  const response = await fetcher(input, {
    credentials: 'same-origin',
    ...init,
    headers: { Accept: 'application/json', ...init.headers }
  });
  if (response.status === 204) return;
  if (!response.ok) {
    let code = 'request_failed';
    let message = `Request failed (${response.status})`;
    try {
      const payload = (await response.json()) as { error?: { code?: unknown; message?: unknown } };
      if (typeof payload.error?.code === 'string') code = payload.error.code;
      if (typeof payload.error?.message === 'string') message = payload.error.message;
    } catch {
      // Keep the bounded generic error for a non-JSON proxy response.
    }
    throw new APIError(message, response.status, code);
  }
  throw new APIError('The Review preparation response is invalid.', response.status, 'invalid_review_pregeneration_response');
}
