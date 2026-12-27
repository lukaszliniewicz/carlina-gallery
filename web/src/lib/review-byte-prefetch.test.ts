import { describe, expect, it, vi } from 'vitest';

import type { GalleryDerivative, TimelineItem } from './gallery';
import {
  ReviewBytePrefetchController,
  isAdmissibleByteSize,
  isReviewBytePrefetchNetworkAllowed,
  reviewBytePrefetchItemLimit,
  reviewBytePrefetchTotalLimit,
  reviewBytePrefetchKey,
  selectAdjacentReviewBytePrefetches,
  selectReviewLightboxTarget
} from './review-byte-prefetch';

const libraryID = '00000000-0000-4000-8000-000000000111';

function item(index: number, bytes = 8, options: Partial<TimelineItem> = {}): TimelineItem {
  const suffix = String(index).padStart(12, '0');
  const derivative: GalleryDerivative = {
    id: `lightbox-${index}`,
    recipe: 'lightbox',
    format: 'avif',
    media_type: 'image/avif',
    width: 1440,
    height: 960,
    bytes
  };
  return {
    asset_id: `00000000-0000-4000-8000-${suffix}`,
    revision_id: `00000000-0000-4000-8001-${suffix}`,
    library_id: libraryID,
    library_name: 'Carlina',
    filename: `${index}.jpg`,
    width: 1600,
    height: 1000,
    captured_at: '2026-08-14T10:00:00Z',
    created_at: '2026-08-14T10:00:00Z',
    date_basis: 'capture',
    focal_x: 0.5,
    focal_y: 0.5,
    derivatives: [derivative],
    derivative_negotiation: {
      policy_version: 3,
      catalogue_formats: ['jpeg'],
      browsing_formats: ['avif', 'jpeg']
    },
    ...options
  };
}

function responseFor(bytes: number, mediaType = 'image/avif', body = new Uint8Array(bytes)) {
  return new Response(body, {
    status: 200,
    headers: {
      'Content-Length': String(bytes),
      'Content-Type': mediaType
    }
  });
}

async function settle() {
  await Promise.resolve();
  await Promise.resolve();
}

describe('Review byte-prefetch selection and bounds', () => {
  it('selects exactly one previous and two next loaded v3 lightbox targets', () => {
    const items = [item(1), item(2), item(3), item(4), item(5)];
    expect(selectAdjacentReviewBytePrefetches(items, 2).map((target) => target.item)).toEqual([
      items[1], items[3], items[4]
    ]);
    expect(selectAdjacentReviewBytePrefetches(items, 2).every((target) => target.item !== items[2])).toBe(true);
  });

  it('uses the first ready advertised browsing format and excludes screen, zoom, v2, and invalid bytes', () => {
    const fallback = item(1, 10, {
      derivatives: [
        { ...item(1).derivatives[0]!, id: 'lightbox-jpeg', format: 'jpeg', media_type: 'image/jpeg' }
      ]
    });
    expect(selectReviewLightboxTarget(fallback)?.derivative.format).toBe('jpeg');
    expect(selectReviewLightboxTarget(item(2, reviewBytePrefetchItemLimit + 1))).toBeNull();
    expect(selectReviewLightboxTarget(item(3, 10, { derivative_negotiation: undefined }))).toBeNull();
    expect(selectReviewLightboxTarget(item(4, 10, {
      derivatives: [{ ...item(4).derivatives[0]!, recipe: 'screen' }, { ...item(4).derivatives[0]!, recipe: 'zoom' }]
    }))).toBeNull();
  });

  it('keys the exact asset, revision, and derivative identity', () => {
    const first = item(1);
    const target = selectReviewLightboxTarget(first)!;
    expect(reviewBytePrefetchKey(first, target.derivative)).toContain(first.asset_id);
    expect(reviewBytePrefetchKey(first, target.derivative)).toContain(first.revision_id);
    expect(reviewBytePrefetchKey(first, { id: 'another-derivative' })).not.toBe(target.key);
    expect(isAdmissibleByteSize(0)).toBe(false);
    expect(isAdmissibleByteSize(reviewBytePrefetchItemLimit + 1)).toBe(false);
    expect(reviewBytePrefetchTotalLimit).toBe(32 * 1024 * 1024);
    expect(() => new ReviewBytePrefetchController({ totalLimitBytes: reviewBytePrefetchTotalLimit + 1 })).toThrow();
  });
});

describe('Review byte-prefetch controller', () => {
  it('issues one same-origin GET at a time and does not refetch a completed duplicate', async () => {
    const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      expect(String(input)).toContain('/api/v1/gallery/derivatives/');
      expect(init).toMatchObject({ method: 'GET', credentials: 'same-origin' });
      expect(init?.cache).toBeUndefined();
      expect(init?.headers).toBeUndefined();
      return responseFor(8);
    });
    const createObjectURL = vi.fn((_: Blob) => `blob:${createObjectURL.mock.calls.length}`);
    const controller = new ReviewBytePrefetchController({ fetcher, createObjectURL });
    const items = [item(1), item(2), item(3), item(4), item(5)];
    controller.update(items, 2);
    controller.update(items, 2);
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(3));
    controller.update(items, 2);
    await settle();
    expect(fetcher).toHaveBeenCalledTimes(3);
    expect(controller.objectURLFor(items[2]!, items[2]!.derivatives[0]!)).toBeNull();
    expect(controller.objectURLs().size).toBe(3);
    controller.close();
  });

  it('does not start the next neighbour until the active transfer settles', async () => {
    const resolvers: Array<(response: Response) => void> = [];
    const fetcher = vi.fn(() => new Promise<Response>((resolve) => resolvers.push(resolve)));
    const controller = new ReviewBytePrefetchController({ fetcher });
    controller.update([item(1), item(2), item(3), item(4), item(5)], 2);
    await settle();
    expect(fetcher).toHaveBeenCalledTimes(1);
    resolvers.shift()!(responseFor(8));
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(2));
    expect(resolvers).toHaveLength(1);
    resolvers.shift()!(responseFor(8));
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(3));
    expect(resolvers).toHaveLength(1);
    controller.close();
  });

  it('rejects status, exact content length, media type, short body, and streamed overflow', async () => {
    const revoke = vi.fn();
    const create = vi.fn((_: Blob) => `blob:${create.mock.calls.length}`);
    const responses = [
      new Response(new Uint8Array(8), { status: 206, headers: { 'Content-Length': '8', 'Content-Type': 'image/avif' } }),
      new Response(new Uint8Array(8), { status: 200, headers: { 'Content-Length': '7', 'Content-Type': 'image/avif' } }),
      responseFor(8, 'image/jpeg'),
      responseFor(8, 'image/avif', new Uint8Array(7)),
      new Response(new ReadableStream<Uint8Array>({
        start(stream) {
          stream.enqueue(new Uint8Array(9));
          stream.close();
        },
        cancel: vi.fn()
      }), { status: 200, headers: { 'Content-Length': '8', 'Content-Type': 'image/avif' } })
    ];
    const fetcher = vi.fn(async () => responses.shift()!);
    const controller = new ReviewBytePrefetchController({ fetcher, createObjectURL: create, revokeObjectURL: revoke });
    for (let index = 0; index < 5; index += 1) {
      controller.update([item(index * 2 + 1, 8), item(index * 2 + 2, 8)], 0);
      await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(index + 1));
    }
    expect(create).not.toHaveBeenCalled();
    expect(controller.objectURLs().size).toBe(0);
    expect(revoke).not.toHaveBeenCalled();
    controller.close();
  });

  it('aborts a speculative target as soon as it becomes visible and rejects stale completion', async () => {
    let resolveFetch!: (response: Response) => void;
    const fetcher = vi.fn((_input: RequestInfo | URL, init?: RequestInit) => new Promise<Response>((resolve) => {
      resolveFetch = resolve;
      init?.signal?.addEventListener('abort', () => undefined);
    }));
    const create = vi.fn((_: Blob) => 'blob:stale');
    const controller = new ReviewBytePrefetchController({ fetcher, createObjectURL: create });
    const items = [item(1), item(2), item(3)];
    controller.update(items, 1);
    expect(fetcher).toHaveBeenCalledTimes(1);
    controller.update(items, 0);
    resolveFetch(responseFor(8));
    await settle();
    expect(create).not.toHaveBeenCalled();
    expect(controller.objectURLs().size).toBe(0);
    controller.close();
  });

  it('aborts an in-flight target that leaves the neighbour window', async () => {
    let signal: AbortSignal | undefined;
    const fetcher = vi.fn((_input: RequestInfo | URL, init?: RequestInit) => {
      signal = init?.signal ?? undefined;
      return new Promise<Response>(() => undefined);
    });
    const controller = new ReviewBytePrefetchController({ fetcher });
    const items = [item(1), item(2), item(3), item(4), item(5), item(6)];
    controller.update(items, 2);
    expect(signal?.aborted).toBe(false);
    controller.update(items, 5);
    expect(signal?.aborted).toBe(true);
    controller.close();
  });

  it('accounts for reservations and keeps the total at or below 32 MiB', async () => {
    const fetcher = vi.fn(async () => responseFor(12));
    const create = vi.fn((_: Blob) => `blob:${create.mock.calls.length}`);
    const revoke = vi.fn();
    const controller = new ReviewBytePrefetchController({
      fetcher,
      createObjectURL: create,
      revokeObjectURL: revoke,
      totalLimitBytes: 32
    });
    const items = [item(1, 12), item(2, 12), item(3, 12), item(4, 12)];
    controller.update(items, 1);
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(3));
    await settle();
    expect(fetcher).toHaveBeenCalledTimes(3);
    expect(controller.objectURLs().size).toBeLessThanOrEqual(2);
    expect(revoke).toHaveBeenCalled();
    controller.close();
  });

  it('evicts stale LRU entries before desired overlap and revokes their URLs', async () => {
    const fetcher = vi.fn(async () => responseFor(8));
    const revoke = vi.fn();
    const controller = new ReviewBytePrefetchController({
      fetcher,
      createObjectURL: vi.fn((_: Blob) => `blob:${fetcher.mock.calls.length}`),
      revokeObjectURL: revoke,
      totalLimitBytes: 32
    });
    const items = [item(1, 8), item(2, 8), item(3, 8), item(4, 8), item(5, 8), item(6, 8)];
    controller.update(items, 2);
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(3));
    controller.update(items, 3);
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(5));
    expect(revoke).toHaveBeenCalled();
    expect(controller.objectURLFor(items[1]!, items[1]!.derivatives[0]!)).toBeNull();
    expect(controller.objectURLFor(items[4]!, items[4]!.derivatives[0]!)).not.toBeNull();
    controller.close();
  });

  it('touches a cached lightbox when it becomes the current Review item', async () => {
    const fetcher = vi.fn(async () => responseFor(8));
    const controller = new ReviewBytePrefetchController({
      fetcher,
      createObjectURL: vi.fn((_: Blob) => `blob:${fetcher.mock.calls.length}`),
      totalLimitBytes: 32
    });
    const items = [item(1, 8), item(2, 8), item(3, 8), item(4, 8), item(5, 8), item(6, 8)];
    controller.update(items, 2);
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(3));
    controller.update(items, 1);
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(5));
    controller.update(items, 5);
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(6));
    expect(controller.objectURLFor(items[1]!, items[1]!.derivatives[0]!)).not.toBeNull();
    expect(controller.objectURLFor(items[3]!, items[3]!.derivatives[0]!)).toBeNull();
    controller.close();
  });

  it('aborts and revokes on network restriction, then resumes the retained window', async () => {
    const signals: AbortSignal[] = [];
    let firstResolve!: (response: Response) => void;
    const fetcher = vi.fn((_input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.signal) signals.push(init.signal);
      if (fetcher.mock.calls.length === 1) {
        return new Promise<Response>((resolve) => {
          firstResolve = resolve;
        });
      }
      return Promise.resolve(responseFor(8));
    });
    const controller = new ReviewBytePrefetchController({ fetcher });
    controller.update([item(1), item(2), item(3)], 1);
    controller.setNetwork({ saveData: true });
    expect(signals[0]?.aborted).toBe(true);
    firstResolve(responseFor(8));
    await settle();
    controller.setNetwork({ saveData: false, effectiveType: '4g', online: true });
    await vi.waitFor(() => expect(fetcher.mock.calls.length).toBeGreaterThan(1));
    expect(isReviewBytePrefetchNetworkAllowed({ saveData: true })).toBe(false);
    expect(isReviewBytePrefetchNetworkAllowed({ effectiveType: '2g' })).toBe(false);
    expect(isReviewBytePrefetchNetworkAllowed({ online: false })).toBe(false);
    controller.close();
  });

  it('clears on Off and authorization failure without retrying the failed session', async () => {
    const revoke = vi.fn();
    const pause = vi.fn();
    const fetcher = vi.fn()
      .mockResolvedValueOnce(responseFor(8))
      .mockResolvedValue(new Response(null, { status: 401 }));
    const controller = new ReviewBytePrefetchController({ fetcher, revokeObjectURL: revoke, onpause: pause });
    controller.update([item(1), item(2)], 0);
    await vi.waitFor(() => expect(controller.objectURLs().size).toBe(1));
    controller.setEnabled(false);
    expect(revoke).toHaveBeenCalledTimes(1);
    controller.setEnabled(true);
    await vi.waitFor(() => expect(pause).toHaveBeenCalledWith('authorization'));
    const callsAfterPause = fetcher.mock.calls.length;
    controller.update([item(1), item(2), item(3)], 1);
    await settle();
    expect(fetcher).toHaveBeenCalledTimes(callsAfterPause);
    expect(controller.objectURLs().size).toBe(0);
    controller.close();
  });

  it('starts disabled under constrained network hints', async () => {
    const fetcher = vi.fn(async () => responseFor(8));
    const controller = new ReviewBytePrefetchController({ fetcher, network: { effectiveType: 'slow-2g' } });
    controller.update([item(1), item(2), item(3)], 1);
    await settle();
    expect(fetcher).not.toHaveBeenCalled();
    controller.setNetwork({ effectiveType: '4g', online: true });
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalled());
    controller.close();
  });

  it('revokes every admitted object URL on close', async () => {
    const revoke = vi.fn();
    const controller = new ReviewBytePrefetchController({
      fetcher: vi.fn(async () => responseFor(8)),
      createObjectURL: vi.fn((_: Blob) => 'blob:admitted'),
      revokeObjectURL: revoke
    });
    controller.update([item(1), item(2)], 0);
    await vi.waitFor(() => expect(controller.objectURLs().size).toBe(1));
    controller.close();
    expect(revoke).toHaveBeenCalledWith('blob:admitted');
  });
});
