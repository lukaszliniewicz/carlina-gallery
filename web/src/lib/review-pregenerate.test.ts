import { describe, expect, it } from 'vitest';

import type { TimelineItem } from './gallery';
import {
  clearReviewPregeneration,
  reviewPregenerateKey,
  reviewPregenerationItems,
  selectAdjacentReviewPregenerates,
  updateReviewPregeneration
} from './review-pregenerate';

function item(index: number, options: Partial<TimelineItem> = {}): TimelineItem {
  const suffix = String(index).padStart(12, '0');
  return {
    asset_id: `00000000-0000-4000-8000-${suffix}`,
    revision_id: `00000000-0000-4000-8001-${suffix}`,
    library_id: '00000000-0000-4000-8000-000000000111',
    library_name: 'Carlina',
    filename: `${index}.jpg`,
    width: 1600,
    height: 1000,
    captured_at: '2026-08-14T10:00:00Z',
    created_at: '2026-08-14T10:00:00Z',
    date_basis: 'capture',
    focal_x: 0.5,
    focal_y: 0.5,
    derivatives: [],
    derivative_negotiation: {
      policy_version: 3,
      catalogue_formats: ['jpeg'],
      browsing_formats: ['avif', 'jpeg']
    },
    ...options
  };
}

describe('review adjacent pregeneration selection', () => {
  it('selects only the immediate loaded neighbours with exactly one v3 browsing format', () => {
    const items = [item(1), item(2), item(3), item(4), item(5)];

    expect(selectAdjacentReviewPregenerates(items, 2)).toMatchObject([
      { item: items[1], recipe: 'lightbox', format: 'avif' },
      { item: items[3], recipe: 'lightbox', format: 'avif' },
      { item: items[4], recipe: 'lightbox', format: 'avif' }
    ]);
  });

  it('keeps one previous and two following loaded items, with no current item', () => {
    const items = [item(1), item(2), item(3), item(4), item(5)];
    const targets = selectAdjacentReviewPregenerates(items, 1);
    expect(targets.map((target) => target.item)).toEqual([items[0], items[2], items[3]]);
    expect(targets.every((target) => target.item !== items[1])).toBe(true);
    expect(reviewPregenerationItems(targets)).toEqual(targets.map((target) => ({
      asset_id: target.item.asset_id,
      revision_id: target.item.revision_id,
      recipe: 'lightbox',
      format: 'avif'
    })));
  });

  it('honours page bounds, does not cross into v1, and skips an exact ready lightbox rendition', () => {
    const ready = item(2, {
      derivatives: [
        {
          id: 'ready-lightbox-avif',
          recipe: 'lightbox',
          format: 'avif',
          media_type: 'image/avif',
          width: 1600,
          height: 1000,
          bytes: 1000
        }
      ]
    });
    const legacy = item(3, { derivative_negotiation: undefined });

    expect(selectAdjacentReviewPregenerates([item(1), ready, legacy], 0)).toEqual([]);
    expect(selectAdjacentReviewPregenerates([item(1), ready, legacy], 1)).toEqual([
      expect.objectContaining({ item: item(1), recipe: 'lightbox', format: 'avif' })
    ]);
    expect(selectAdjacentReviewPregenerates([item(1), ready, legacy], -1)).toEqual([]);
    expect(selectAdjacentReviewPregenerates([item(1), ready, legacy], 3)).toEqual([]);
  });

  it('keys duplicate suppression by asset, revision, recipe, and format', () => {
    const current = item(5);
    expect(reviewPregenerateKey(current, 'lightbox', 'avif')).toBe(
      `${current.asset_id}\u0000${current.revision_id}\u0000lightbox\u0000avif`
    );
    expect(reviewPregenerateKey({ ...current, revision_id: item(6).revision_id }, 'lightbox', 'avif')).not.toBe(
      reviewPregenerateKey(current, 'lightbox', 'avif')
    );
  });
});

describe('Review pregeneration API contract', () => {
  const target = {
    asset_id: '00000000-0000-4000-8000-000000000001',
    revision_id: '00000000-0000-4000-8001-000000000001',
    recipe: 'lightbox' as const,
    format: 'avif' as const
  };

  it('uses the desired-state path, CSRF, and no media-byte requests', async () => {
    const calls: Array<[RequestInfo | URL, RequestInit | undefined]> = [];
    const fetcher = async (input: RequestInfo | URL, init?: RequestInit) => {
      calls.push([input, init]);
      return new Response(null, { status: 204 });
    };
    await updateReviewPregeneration(12, [target], 'csrf', { fetcher });
    expect(calls).toHaveLength(1);
    expect(calls[0]?.[0]).toBe('/api/v1/review/pregeneration');
    expect(calls[0]?.[1]?.method).toBe('PUT');
    expect(calls[0]?.[1]?.headers).toMatchObject({ 'X-CSRF-Token': 'csrf' });
    expect(JSON.parse(String(calls[0]?.[1]?.body))).toEqual({ generation: 12, targets: [target] });
    expect(String(calls[0]?.[0])).not.toContain('/media/');
  });

  it('clears the projection with a monotonic generation and DELETE body', async () => {
    let request: RequestInit | undefined;
    const fetcher = async (_input: RequestInfo | URL, init?: RequestInit) => {
      request = init;
      return new Response(null, { status: 204 });
    };
    await clearReviewPregeneration(13, 'csrf', { fetcher });
    expect(request?.method).toBe('DELETE');
    expect(request?.headers).toMatchObject({ 'X-CSRF-Token': 'csrf' });
    expect(JSON.parse(String(request?.body))).toEqual({ generation: 13, targets: [] });
  });
});
