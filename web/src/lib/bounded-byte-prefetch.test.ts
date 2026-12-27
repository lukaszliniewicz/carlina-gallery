import { describe, expect, it, vi } from 'vitest';

import type { GalleryDerivative } from './gallery';
import {
  BoundedBytePrefetchController,
  type BoundedBytePrefetchTarget
} from './bounded-byte-prefetch';

function target(index: number, bytes = 4): BoundedBytePrefetchTarget {
  const derivative: GalleryDerivative = {
    id: `derivative-${index}`,
    recipe: 'lightbox',
    format: 'avif',
    media_type: 'image/avif',
    width: 1440,
    height: 960,
    bytes
  };
  return {
    key: `target-${index}`,
    derivative,
    url: `/api/v1/gallery/derivatives/${derivative.id}`,
    expectedBytes: bytes
  };
}

function responseFor(bytes: number): Response {
  return new Response(new Uint8Array(bytes), {
    status: 200,
    headers: {
      'Content-Length': String(bytes),
      'Content-Type': 'image/avif'
    }
  });
}

async function settle(): Promise<void> {
  await Promise.resolve();
  await Promise.resolve();
}

describe('bounded browser-byte prefetch core', () => {
  it('runs two transfers concurrently while counting reservations against the total', async () => {
    const resolvers: Array<(response: Response) => void> = [];
    const fetcher = vi.fn(() => new Promise<Response>((resolve) => resolvers.push(resolve)));
    const controller = new BoundedBytePrefetchController({
      itemLimitBytes: 8,
      totalLimitBytes: 8,
      concurrency: 2,
      fetcher
    });
    controller.updateDesired([target(1), target(2), target(3)]);
    await settle();

    expect(fetcher).toHaveBeenCalledTimes(2);
    expect(controller.activeCount).toBe(2);
    expect(controller.reservedBytes).toBe(8);
    expect(controller.completedBytes + controller.reservedBytes).toBeLessThanOrEqual(8);
    controller.close();
  });

  it('moves a completed response out of its reservation before publishing it', async () => {
    const observedTotals: number[] = [];
    const controller = new BoundedBytePrefetchController<BoundedBytePrefetchTarget>({
      itemLimitBytes: 8,
      totalLimitBytes: 8,
      concurrency: 2,
      fetcher: vi.fn(async () => responseFor(4)),
      onchange: () => observedTotals.push(controller.completedBytes + controller.reservedBytes)
    });

    controller.updateDesired([target(1), target(2)]);
    await vi.waitFor(() => expect(controller.objectURLs().size).toBe(2));
    expect(observedTotals.length).toBeGreaterThan(0);
    expect(Math.max(...observedTotals)).toBeLessThanOrEqual(8);
    controller.close();
  });

  it('touches a protected visible entry before later LRU eviction', async () => {
    let objectURL = 0;
    const controller = new BoundedBytePrefetchController({
      itemLimitBytes: 4,
      totalLimitBytes: 8,
      concurrency: 1,
      fetcher: vi.fn(async () => responseFor(4)),
      createObjectURL: vi.fn((_: Blob) => `blob:${++objectURL}`)
    });
    const first = target(1);
    const second = target(2);
    controller.updateDesired([first, second]);
    await vi.waitFor(() => expect(controller.objectURLs().size).toBe(2));

    controller.updateDesired([], new Set([first.key]));
    controller.updateDesired([target(3)]);
    await vi.waitFor(() => expect(controller.objectURLs().has('derivative-3')).toBe(true));
    expect(controller.objectURLs().has('derivative-1')).toBe(true);
    expect(controller.objectURLs().has('derivative-2')).toBe(false);
    controller.close();
  });

  it('keeps valid overlap and aborts only the obsolete run', async () => {
    const pending = new Map<string, { resolve: (response: Response) => void; signal?: AbortSignal }>();
    const fetcher = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const key = String(input).split('/').pop()!;
      return new Promise<Response>((resolve) => {
        pending.set(key, { resolve, signal: init?.signal ?? undefined });
      });
    });
    const create = vi.fn((_: Blob) => `blob:${create.mock.calls.length}`);
    const controller = new BoundedBytePrefetchController({
      itemLimitBytes: 8,
      totalLimitBytes: 16,
      concurrency: 2,
      fetcher,
      createObjectURL: create
    });
    const first = target(1);
    const obsolete = target(2);
    const replacement = target(3);
    controller.updateDesired([first, obsolete]);
    await settle();
    controller.updateDesired([first, replacement]);
    expect(pending.get('derivative-2')?.signal?.aborted).toBe(true);

    pending.get('derivative-1')!.resolve(responseFor(4));
    await vi.waitFor(() => expect(controller.objectURLs().has('derivative-1')).toBe(true));
    expect(controller.objectURLs().has('derivative-2')).toBe(false);

    pending.get('derivative-2')!.resolve(responseFor(4));
    await settle();
    expect(controller.objectURLs().has('derivative-1')).toBe(true);
    controller.close();
  });

  it('manual mode waits for startAvailable and does not pump on completion', async () => {
    const resolvers: Array<(response: Response) => void> = [];
    const needsWork = vi.fn();
    const fetcher = vi.fn(() => new Promise<Response>((resolve) => resolvers.push(resolve)));
    const controller = new BoundedBytePrefetchController({
      itemLimitBytes: 8,
      totalLimitBytes: 16,
      concurrency: 2,
      autoStart: false,
      fetcher,
      onneedswork: needsWork
    });
    controller.updateDesired([target(1), target(2), target(3)]);
    expect(fetcher).not.toHaveBeenCalled();
    expect(needsWork).toHaveBeenCalled();

    controller.startAvailable();
    expect(fetcher).toHaveBeenCalledTimes(2);
    expect(controller.activeCount).toBe(2);
    expect(controller.completedBytes + controller.reservedBytes).toBeLessThanOrEqual(16);
    resolvers.shift()!(responseFor(4));
    await vi.waitFor(() => expect(controller.completedBytes).toBe(4));
    expect(fetcher).toHaveBeenCalledTimes(2);
    expect(needsWork).toHaveBeenCalledTimes(2);

    controller.startAvailable();
    expect(fetcher).toHaveBeenCalledTimes(3);
    controller.close();
  });

  it('validates fixed positive bounds and sends the optional low-priority hint', async () => {
    const fetcher = vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      expect((init as RequestInit & { priority?: string }).priority).toBe('low');
      return responseFor(4);
    });
    expect(() => new BoundedBytePrefetchController({ itemLimitBytes: 0, totalLimitBytes: 1, concurrency: 1 })).toThrow();
    expect(() => new BoundedBytePrefetchController({ itemLimitBytes: 1, totalLimitBytes: 0, concurrency: 1 })).toThrow();
    expect(() => new BoundedBytePrefetchController({ itemLimitBytes: 1, totalLimitBytes: 1, concurrency: 0 })).toThrow();

    const controller = new BoundedBytePrefetchController({
      itemLimitBytes: 4,
      totalLimitBytes: 4,
      concurrency: 1,
      fetcher,
      lowPriority: true
    });
    controller.updateDesired([target(1)]);
    await vi.waitFor(() => expect(controller.objectURLs().size).toBe(1));
    controller.close();
  });
});
