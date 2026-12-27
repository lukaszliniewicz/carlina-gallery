import { describe, expect, it, vi } from 'vitest';

import type { GalleryDerivative, TimelineItem } from './gallery';
import {
  buildTimelineBytePrefetchViewport,
  isTimelineByteSizeAdmissible,
  selectTimelineBytePrefetchTarget,
  TimelineBytePrefetchController,
  timelineBytePrefetchCandidateLimit,
  timelineBytePrefetchScopeSignature,
  type TimelineBytePrefetchCardSnapshot
} from './timeline-byte-prefetch';

const libraryID = '00000000-0000-4000-8000-000000000111';

function item(index: number, options: { derivatives?: GalleryDerivative[]; policy?: 1 | 2 | 3 } = {}): TimelineItem {
  const suffix = String(index).padStart(12, '0');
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
    derivatives: options.derivatives ?? responsiveDerivatives(index),
    derivative_negotiation: {
      policy_version: options.policy ?? 3,
      catalogue_formats: ['avif', 'jpeg'],
      browsing_formats: ['avif', 'jpeg']
    }
  };
}

function derivative(id: string, recipe: GalleryDerivative['recipe'], width: number, bytes = 4): GalleryDerivative {
  return {
    id,
    recipe,
    format: 'avif',
    media_type: 'image/avif',
    width,
    height: Math.round(width * 0.625),
    bytes
  };
}

function responsiveDerivatives(index: number): GalleryDerivative[] {
  return [
    derivative(`dense-${index}`, 'dense', 320),
    derivative(`tile-${index}`, 'tile', 768),
    derivative(`catalogue-${index}`, 'catalogue', 768),
    derivative(`lightbox-${index}`, 'lightbox', 1440),
    { ...derivative(`screen-${index}`, 'screen', 2560), bytes: 4 },
    { ...derivative(`zoom-${index}`, 'zoom', 4096), bytes: 4 }
  ];
}

function card(
  photograph: TimelineItem,
  top: number,
  left = 0,
  bottom = top + 80,
  width = 160,
  currentSrc?: string
): TimelineBytePrefetchCardSnapshot {
  return { item: photograph, top, bottom, left, width, currentSrc };
}

describe('Timeline byte-prefetch target selection', () => {
  it('prefers the exact server derivative matching currentSrc', () => {
    const photograph = item(1);
    const selected = selectTimelineBytePrefetchTarget(
      photograph,
      'grid',
      'comfortable',
      { width: 150, currentSrc: '/api/v1/gallery/derivatives/tile-1' },
      2
    );
    expect(selected?.derivative.id).toBe('tile-1');
  });

  it('chooses the first negotiated format group at or above CSS width times DPR', () => {
    const photograph = item(2);
    expect(selectTimelineBytePrefetchTarget(photograph, 'grid', 'comfortable', { width: 180 }, 2)?.derivative.id).toBe('tile-2');
    expect(selectTimelineBytePrefetchTarget(photograph, 'grid', 'comfortable', { width: 600 }, 2)?.derivative.id).toBe('tile-2');
  });

  it('keeps v3 candidates inside the layout family and excludes invalid/screen/zoom bytes', () => {
    expect(selectTimelineBytePrefetchTarget(item(3), 'grid', 'comfortable')?.derivative.recipe).toBe('dense');
    expect(selectTimelineBytePrefetchTarget(item(4), 'mosaic', 'comfortable')?.derivative.recipe).toBe('catalogue');
    expect(selectTimelineBytePrefetchTarget(item(5, { policy: 2 }), 'grid', 'comfortable')).toBeNull();
    expect(selectTimelineBytePrefetchTarget(item(6, {
      derivatives: [{ ...derivative('screen-only', 'screen', 2560), bytes: 4 }]
    }), 'grid', 'comfortable')).toBeNull();
    expect(selectTimelineBytePrefetchTarget(item(7, {
      derivatives: [{ ...derivative('dense-too-large', 'dense', 320), bytes: 12 * 1024 * 1024 + 1 }]
    }), 'grid', 'comfortable')).toBeNull();
    expect(isTimelineByteSizeAdmissible(0)).toBe(false);
  });
});

describe('Timeline byte-prefetch viewport geometry', () => {
  it('protects visible cards, selects exactly one viewport ahead, excludes behind, and sorts visually', () => {
    const visible = item(1);
    const firstAhead = item(2);
    const secondAhead = item(3);
    const behind = item(4);
    const viewport = buildTimelineBytePrefetchViewport([
      card(secondAhead, 180, 0, 240),
      card(visible, 0, 0, 80),
      card(behind, -120, 0, -40),
      card(firstAhead, 120, 30, 180)
    ], 100, 'grid', 'comfortable');
    expect(viewport.protectedKeys).toContain(`${visible.asset_id}\u0000${visible.revision_id}\u0000dense-1`);
    expect(viewport.desiredTargets.map((target) => target.item)).toEqual([firstAhead, secondAhead]);
    expect(viewport.desiredTargets.map((target) => target.item)).not.toContain(behind);
  });

  it('uses left position as the visual-order tiebreaker', () => {
    const right = item(20);
    const left = item(21);
    const viewport = buildTimelineBytePrefetchViewport([
      card(right, 120, 80),
      card(left, 120, 10)
    ], 100, 'grid', 'comfortable');
    expect(viewport.desiredTargets.map((target) => target.item)).toEqual([left, right]);
  });

  it('deduplicates exact targets and caps the ordered ahead set at 32', () => {
    const cards = Array.from({ length: timelineBytePrefetchCandidateLimit + 4 }, (_, index) => card(item(index + 1), 120 + index, 100 - index));
    cards.push(card(cards[0]!.item, 130, 1));
    const viewport = buildTimelineBytePrefetchViewport(cards, 100, 'grid', 'comfortable');
    expect(viewport.desiredTargets).toHaveLength(timelineBytePrefetchCandidateLimit);
    expect(new Set(viewport.desiredTargets.map((target) => target.key)).size).toBe(timelineBytePrefetchCandidateLimit);
    expect(viewport.desiredTargets[0]?.item).toBe(cards.at(-1)!.item);
  });

  it('binds the canonical scope to sorted libraries and display/query epochs', () => {
    const first = timelineBytePrefetchScopeSignature({
      query: { libraryIDs: ['b', 'a'], sort: 'capture_newest' },
      libraryIDs: ['b', 'a'],
      folderContext: null,
      layout: 'mosaic',
      thumbnailSize: 'comfortable',
      epoch: 1
    });
    const second = timelineBytePrefetchScopeSignature({
      query: { libraryIDs: ['a', 'b'], sort: 'capture_newest' },
      libraryIDs: ['a', 'b'],
      folderContext: null,
      layout: 'mosaic',
      thumbnailSize: 'comfortable',
      epoch: 1
    });
    const changedEpoch = timelineBytePrefetchScopeSignature({
      query: { libraryIDs: ['a', 'b'], sort: 'capture_newest' },
      libraryIDs: ['a', 'b'],
      folderContext: null,
      layout: 'mosaic',
      thumbnailSize: 'comfortable',
      epoch: 2
    });
    expect(first).toBe(second);
    expect(first).not.toBe(changedEpoch);
  });
});

type FakeIdle = { id: number; callback: (deadline: { timeRemaining: () => number }) => void };

class FakeTimelineObserver {
  static current: FakeTimelineObserver | null = null;
  private readonly callback: (entries: readonly { target: Element; isIntersecting: boolean }[]) => void;
  private readonly nodes = new Set<Element>();

  constructor(callback: (entries: readonly { target: Element; isIntersecting: boolean }[]) => void) {
    this.callback = callback;
    FakeTimelineObserver.current = this;
  }

  observe(node: Element) {
    this.nodes.add(node);
  }

  unobserve(node: Element) {
    this.nodes.delete(node);
  }

  disconnect() {
    this.nodes.clear();
  }

  emit(node: Element, isIntersecting: boolean) {
    if (this.nodes.has(node)) this.callback([{ target: node, isIntersecting }]);
  }
}

class FakeTimelineResizeObserver {
  static current: FakeTimelineResizeObserver | null = null;
  private readonly callback: () => void;
  private readonly nodes = new Set<Element>();

  constructor(callback: () => void) {
    this.callback = callback;
    FakeTimelineResizeObserver.current = this;
  }

  observe(node: Element) {
    this.nodes.add(node);
  }

  unobserve(node: Element) {
    this.nodes.delete(node);
  }

  disconnect() {
    this.nodes.clear();
  }

  emit(node: Element) {
    if (this.nodes.has(node)) this.callback();
  }
}

function fakeRuntime() {
  let nextID = 1;
  const animationFrames = new Map<number, (timestamp: number) => void>();
  const idleCallbacks: FakeIdle[] = [];
  const listeners = new Map<string, () => void>();
  const visibilityListeners = new Map<string, () => void>();
  const runtimeWindow = {
    innerHeight: 100,
    devicePixelRatio: 1,
    requestAnimationFrame: (callback: (timestamp: number) => void) => {
      const id = nextID++;
      animationFrames.set(id, callback);
      return id;
    },
    cancelAnimationFrame: (id: number) => animationFrames.delete(id),
    requestIdleCallback: (callback: (deadline: { timeRemaining: () => number }) => void) => {
      const id = nextID++;
      idleCallbacks.push({ id, callback });
      return id;
    },
    cancelIdleCallback: (id: number) => {
      const index = idleCallbacks.findIndex((candidate) => candidate.id === id);
      if (index >= 0) idleCallbacks.splice(index, 1);
    },
    addEventListener: (type: string, listener: () => void) => listeners.set(type, listener),
    removeEventListener: (type: string) => listeners.delete(type)
  };
  const runtimeDocument = {
    hidden: false,
    addEventListener: (type: string, listener: () => void) => visibilityListeners.set(type, listener),
    removeEventListener: (type: string) => visibilityListeners.delete(type)
  };
  return {
    window: runtimeWindow,
    document: runtimeDocument,
    IntersectionObserver: FakeTimelineObserver,
    ResizeObserver: FakeTimelineResizeObserver,
    runAnimationFrame() {
      const callback = [...animationFrames.values()][0];
      if (callback) {
        const id = [...animationFrames.entries()][0]![0];
        animationFrames.delete(id);
        callback(0);
      }
    },
    runIdle(timeRemaining: number) {
      const idle = idleCallbacks.shift();
      idle?.callback({ timeRemaining: () => timeRemaining });
    },
    scroll() {
      listeners.get('scroll')?.();
    },
    setHidden(hidden: boolean) {
      runtimeDocument.hidden = hidden;
      visibilityListeners.get('visibilitychange')?.();
    }
  };
}

function fakeCard(photograph: TimelineItem, top: number): HTMLElement {
  return {
    getBoundingClientRect: () => ({ top, bottom: top + 80, left: 0, width: 160 }),
    querySelector: () => null
  } as unknown as HTMLElement;
}

describe('Timeline byte-prefetch browser coordinator', () => {
  it('does not fetch before true idle and reschedules a zero-budget callback', async () => {
    const runtime = fakeRuntime();
    const fetcher = vi.fn(async () => new Response(new Uint8Array(4), {
      status: 200,
      headers: { 'Content-Length': '4', 'Content-Type': 'image/avif' }
    }));
    const controller = new TimelineBytePrefetchController({ fetcher, runtime });
    const photograph = item(80);
    const node = fakeCard(photograph, 120);
    controller.register(node, photograph);
    controller.setScope('scope-1');
    expect(controller.start()).toBe(true);
    FakeTimelineObserver.current!.emit(node, true);
    runtime.runAnimationFrame();
    expect(fetcher).not.toHaveBeenCalled();
    runtime.runIdle(0);
    expect(fetcher).not.toHaveBeenCalled();
    runtime.runIdle(1);
    await Promise.resolve();
    expect(fetcher).toHaveBeenCalledTimes(1);
    controller.close();
  });

  it('silently disables speculation when the required browser idle seam is unavailable', () => {
    const runtime = fakeRuntime();
    (runtime.window as { requestIdleCallback?: typeof runtime.window.requestIdleCallback }).requestIdleCallback = undefined;
    const fetcher = vi.fn();
    const controller = new TimelineBytePrefetchController({ fetcher, runtime });
    expect(controller.start()).toBe(false);
    controller.close();
    expect(fetcher).not.toHaveBeenCalled();
  });

  it('reprojects the exact blob target when a card reflows without a window resize', async () => {
    const runtime = fakeRuntime();
    const published: ReadonlyMap<string, string>[] = [];
    let nextObjectURL = 0;
    const fetcher = vi.fn(async () => new Response(new Uint8Array(4), {
      status: 200,
      headers: { 'Content-Length': '4', 'Content-Type': 'image/avif' }
    }));
    const photograph = item(84);
    let width = 160;
    const node = {
      getBoundingClientRect: () => ({ top: 120, bottom: 200, left: 0, width }),
      querySelector: () => null
    } as unknown as HTMLElement;
    const controller = new TimelineBytePrefetchController({
      fetcher,
      createObjectURL: () => `blob:timeline-${++nextObjectURL}`,
      revokeObjectURL: vi.fn(),
      onchange: (objectURLs) => published.push(new Map(objectURLs)),
      runtime
    });
    controller.register(node, photograph);
    controller.setDisplay('grid', 'comfortable');
    controller.setScope('scope-1');
    controller.start();
    FakeTimelineObserver.current!.emit(node, true);
    runtime.runAnimationFrame();
    runtime.runIdle(1);
    await vi.waitFor(() => expect(published.map((objectURLs) => [...objectURLs.entries()])).toContainEqual([
      ['dense-84', 'blob:timeline-1']
    ]));

    width = 500;
    FakeTimelineResizeObserver.current!.emit(node);
    runtime.runAnimationFrame();
    expect(published.at(-1)?.has('dense-84')).toBe(false);
    runtime.runIdle(1);
    await vi.waitFor(() => expect(published.at(-1)?.get('tile-84')).toBe('blob:timeline-2'));
    expect(published.at(-1)?.has('dense-84')).toBe(false);
    controller.close();
  });

  it('aborts an ahead transfer as soon as its card becomes visible', async () => {
    const runtime = fakeRuntime();
    let signal: AbortSignal | undefined;
    const fetcher = vi.fn((_input: RequestInfo | URL, init?: RequestInit) => {
      signal = init?.signal ?? undefined;
      return new Promise<Response>(() => undefined);
    });
    const photograph = item(81);
    let top = 120;
    const node = {
      getBoundingClientRect: () => ({ top, bottom: top + 80, left: 0, width: 160 }),
      querySelector: () => null
    } as unknown as HTMLElement;
    const controller = new TimelineBytePrefetchController({ fetcher, runtime });
    controller.register(node, photograph);
    controller.setScope('scope-1');
    controller.start();
    FakeTimelineObserver.current!.emit(node, true);
    runtime.runAnimationFrame();
    runtime.runIdle(1);
    await Promise.resolve();
    expect(fetcher).toHaveBeenCalledTimes(1);
    top = 0;
    runtime.scroll();
    runtime.runAnimationFrame();
    expect(signal?.aborted).toBe(true);
    controller.close();
  });

  it('clears active work when hidden or Off and resumes from a fresh observation', async () => {
    const runtime = fakeRuntime();
    let signal: AbortSignal | undefined;
    const fetcher = vi.fn((_input: RequestInfo | URL, init?: RequestInit) => {
      signal = init?.signal ?? undefined;
      return new Promise<Response>(() => undefined);
    });
    const photograph = item(82);
    const node = fakeCard(photograph, 120);
    const controller = new TimelineBytePrefetchController({ fetcher, runtime });
    controller.register(node, photograph);
    controller.setScope('scope-1');
    controller.start();
    FakeTimelineObserver.current!.emit(node, true);
    runtime.runAnimationFrame();
    runtime.runIdle(1);
    await Promise.resolve();
    expect(fetcher).toHaveBeenCalledTimes(1);
    runtime.setHidden(true);
    expect(signal?.aborted).toBe(true);
    controller.setEnabled(false);
    runtime.setHidden(false);
    controller.setEnabled(true);
    FakeTimelineObserver.current!.emit(node, true);
    runtime.runAnimationFrame();
    expect(fetcher).toHaveBeenCalledTimes(1);
    controller.close();
  });

  it('clears the old desired window before a resume can schedule idle work', async () => {
    const runtime = fakeRuntime();
    const fetcher = vi.fn(() => new Promise<Response>(() => undefined));
    const photograph = item(83);
    const node = fakeCard(photograph, 120);
    const controller = new TimelineBytePrefetchController({ fetcher, runtime });
    controller.register(node, photograph);
    controller.setScope('scope-1');
    controller.start();
    FakeTimelineObserver.current!.emit(node, true);
    runtime.runAnimationFrame();
    controller.setEnabled(false);
    controller.setEnabled(true);
    runtime.runIdle(1);
    await Promise.resolve();
    expect(fetcher).not.toHaveBeenCalled();
    controller.close();
  });
});
