import { describe, expect, it, vi } from 'vitest';

import type { GalleryDerivative, TimelineItem } from './gallery';
import { TimelineBytePrefetchController } from './timeline-byte-prefetch';
import {
  buildTimelineVirtualLayout,
  calculateTimelineVirtualWindow,
  findTimelineScrollAnchor,
  findTimelineVirtualCard,
  scrollTopForTimelineAnchor,
  timelineIdentityKey,
  TIMELINE_VIRTUAL_MAX_CARDS,
  TIMELINE_VIRTUAL_MAX_GROUPS,
  type TimelineCardIdentity,
  type TimelineVirtualGroup,
  type TimelineVirtualLayout
} from './timeline-virtualization';

const libraryID = '00000000-0000-4000-8000-000000000111';

function item(index: number): TimelineItem {
  const suffix = String(index).padStart(12, '0');
  const derivative: GalleryDerivative = {
    id: `catalogue-${index}`,
    recipe: 'catalogue',
    format: 'avif',
    media_type: 'image/avif',
    width: 768,
    height: 512,
    bytes: 4
  };
  return {
    asset_id: `00000000-0000-4000-8000-${suffix}`,
    revision_id: `00000000-0000-4000-8001-${suffix}`,
    library_id: libraryID,
    library_name: 'Carlina',
    filename: `${index}.jpg`,
    width: [3, 4, 16, 9, 1][index % 5] * 100,
    height: [2, 3, 9, 16, 1][index % 5] * 100,
    captured_at: '2026-08-14T10:00:00Z',
    created_at: '2026-08-14T10:00:00Z',
    date_basis: 'capture',
    focal_x: 0.5,
    focal_y: 0.5,
    derivatives: [derivative],
    derivative_negotiation: {
      policy_version: 3,
      catalogue_formats: ['avif'],
      browsing_formats: ['avif']
    }
  };
}

function sourceGroups(groupCount = 10, perGroup = 100): TimelineVirtualGroup<TimelineItem>[] {
  let index = 0;
  return Array.from({ length: groupCount }, (_, group) => ({
    key: `g-${group}`,
    label: `Group ${group}`,
    items: Array.from({ length: perGroup }, () => {
      const photograph = item(index++);
      return {
        item: photograph,
        identity: { assetID: photograph.asset_id, revisionID: photograph.revision_id },
        width: photograph.width,
        height: photograph.height
      };
    })
  }));
}

type FakeIdle = { id: number; callback: (deadline: { timeRemaining: () => number }) => void };

class RuntimeIntersectionObserver {
  static current: RuntimeIntersectionObserver | null = null;
  private readonly callback: (entries: readonly { target: Element; isIntersecting: boolean }[]) => void;
  private readonly observed = new Set<Element>();

  constructor(callback: (entries: readonly { target: Element; isIntersecting: boolean }[]) => void) {
    this.callback = callback;
    RuntimeIntersectionObserver.current = this;
  }

  observe(node: Element) {
    this.observed.add(node);
  }

  unobserve(node: Element) {
    this.observed.delete(node);
  }

  disconnect() {
    this.observed.clear();
  }

  emit(node: Element, isIntersecting: boolean) {
    if (this.observed.has(node)) this.callback([{ target: node, isIntersecting }]);
  }

  has(node: Element) {
    return this.observed.has(node);
  }
}

class RuntimeResizeObserver {
  static current: RuntimeResizeObserver | null = null;
  private readonly callback: () => void;
  private readonly observed = new Set<Element>();

  constructor(callback: () => void) {
    this.callback = callback;
    RuntimeResizeObserver.current = this;
  }

  observe(node: Element) {
    this.observed.add(node);
  }

  unobserve(node: Element) {
    this.observed.delete(node);
  }

  disconnect() {
    this.observed.clear();
  }

  emit(node: Element) {
    if (this.observed.has(node)) this.callback();
  }
}

function createRuntime() {
  let nextID = 1;
  const frames = new Map<number, (timestamp: number) => void>();
  const idle: FakeIdle[] = [];
  const listeners = new Map<string, () => void>();
  const visibilityListeners = new Map<string, () => void>();
  const runtimeWindow = {
    innerHeight: 600,
    devicePixelRatio: 1,
    requestAnimationFrame: (callback: (timestamp: number) => void) => {
      const id = nextID++;
      frames.set(id, callback);
      return id;
    },
    cancelAnimationFrame: (id: number) => frames.delete(id),
    requestIdleCallback: (callback: (deadline: { timeRemaining: () => number }) => void) => {
      const id = nextID++;
      idle.push({ id, callback });
      return id;
    },
    cancelIdleCallback: (id: number) => {
      const index = idle.findIndex((candidate) => candidate.id === id);
      if (index >= 0) idle.splice(index, 1);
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
    IntersectionObserver: RuntimeIntersectionObserver,
    ResizeObserver: RuntimeResizeObserver,
    runFrame() {
      const entry = frames.entries().next().value as [number, (timestamp: number) => void] | undefined;
      if (!entry) return;
      frames.delete(entry[0]);
      entry[1](0);
    },
    runIdle(timeRemaining: number) {
      idle.shift()?.callback({ timeRemaining: () => timeRemaining });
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

type MountedCard = {
  identity: TimelineCardIdentity;
  node: HTMLElement;
  destroy: () => void;
  focus: () => void;
};

/**
 * A browser-equivalent test seam for the two Svelte actions owned by
 * GalleryView. It mounts the current virtual window, destroys cards which
 * leave it, and keeps the full loaded list/selection separate from the DOM.
 */
class MountedTimelineSurface {
  private layout: TimelineVirtualLayout<TimelineItem>;
  private readonly mounted = new Map<string, MountedCard>();
  private readonly selected = new Set<string>();
  private scrollTop = 0;
  private origin: TimelineCardIdentity | null = null;
  private focused: string | null = null;

  constructor(
    private readonly groups: readonly TimelineVirtualGroup<TimelineItem>[],
    private readonly options: Parameters<typeof buildTimelineVirtualLayout<TimelineItem>>[1],
    private readonly viewportHeight: number,
    private readonly prefetch: TimelineBytePrefetchController
  ) {
    this.layout = buildTimelineVirtualLayout(groups, options);
  }

  render(scrollTop: number, pinned: TimelineCardIdentity | null = null) {
    this.scrollTop = scrollTop;
    const window = calculateTimelineVirtualWindow(this.layout, scrollTop, this.viewportHeight, pinned);
    const wanted = new Set(window.cards.map((card) => timelineIdentityKey(card.identity)));
    for (const [key, card] of this.mounted) {
      if (wanted.has(key)) continue;
      card.destroy();
      this.mounted.delete(key);
    }
    for (const card of window.cards) {
      const key = timelineIdentityKey(card.identity);
      if (this.mounted.has(key)) continue;
      const node = {
        getBoundingClientRect: () => ({
          top: card.y - this.scrollTop,
          bottom: card.y - this.scrollTop + card.height,
          left: card.x,
          width: card.width
        }),
        querySelector: () => null
      } as unknown as HTMLElement;
      const action = this.prefetch.register(node, card.item);
      this.mounted.set(key, {
        identity: card.identity,
        node,
        destroy: action.destroy,
        focus: () => { this.focused = key; }
      });
    }
    return window;
  }

  reflow(width: number, columns: number) {
    const anchor = findTimelineScrollAnchor(this.layout, this.scrollTop);
    this.layout = buildTimelineVirtualLayout(this.groups, { ...this.options, width, columns });
    const nextScrollTop = anchor ? scrollTopForTimelineAnchor(this.layout, anchor) : 0;
    this.render(nextScrollTop ?? 0);
    return { anchor, nextScrollTop };
  }

  selectLoaded(limit: number) {
    for (const group of this.groups) {
      for (const entry of group.items) {
        if (this.selected.size >= limit) return;
        this.selected.add(entry.identity.assetID);
      }
    }
  }

  openReview(identity: TimelineCardIdentity) {
    this.origin = identity;
    this.render(this.scrollTop, identity);
  }

  closeReview() {
    const origin = this.origin;
    this.origin = null;
    if (!origin) return;
    const card = findTimelineVirtualCard(this.layout, origin);
    if (!card) return;
    this.scrollTop = Math.max(0, card.y - Math.max(0, (this.viewportHeight - card.height) / 2));
    this.render(this.scrollTop);
    this.mounted.get(timelineIdentityKey(origin))?.focus();
  }

  get layoutHeight() {
    return this.layout.height;
  }

  get mountedCards() {
    return [...this.mounted.values()];
  }

  get selectedCount() {
    return this.selected.size;
  }

  get currentScrollTop() {
    return this.scrollTop;
  }

  get focusedKey() {
    return this.focused;
  }
}

function responseFor(bytes: number) {
  return new Response(new Uint8Array(bytes), {
    status: 200,
    headers: { 'Content-Length': String(bytes), 'Content-Type': 'image/avif' }
  });
}

describe('mounted Timeline virtualization behavior', () => {
  it('mounts only a bounded card/group window while retaining a 1,000-item loaded authority', () => {
    const groups = sourceGroups();
    const runtime = createRuntime();
    const controller = new TimelineBytePrefetchController({ fetcher: vi.fn(async () => responseFor(4)), runtime });
    controller.setScope('loaded-timeline');
    expect(controller.start()).toBe(true);
    const surface = new MountedTimelineSurface(
      groups,
      { mode: 'mosaic', width: 1200, columns: 5, gap: 16, showDetails: true },
      600,
      controller
    );

    const initial = surface.render(0);
    expect(groups.flatMap((group) => group.items)).toHaveLength(1000);
    expect(surface.mountedCards).toHaveLength(initial.cards.length);
    expect(surface.mountedCards.length).toBeLessThanOrEqual(TIMELINE_VIRTUAL_MAX_CARDS);
    expect(initial.groups.length).toBeLessThanOrEqual(TIMELINE_VIRTUAL_MAX_GROUPS);

    const middle = surface.render(surface.layoutHeight / 2);
    expect(middle.cards.length).toBeLessThanOrEqual(TIMELINE_VIRTUAL_MAX_CARDS);
    expect(middle.groups.length).toBeLessThanOrEqual(TIMELINE_VIRTUAL_MAX_GROUPS);
    expect(surface.mountedCards.length).toBeLessThanOrEqual(TIMELINE_VIRTUAL_MAX_CARDS);
    controller.close();
  });

  it('destroys stale mounted prefetch actions, keeps offscreen selection, and restores exact Review focus after reflow', async () => {
    const groups = sourceGroups(4, 100);
    const runtime = createRuntime();
    let staleSignal: AbortSignal | undefined;
    const fetcher = vi.fn((_input: RequestInfo | URL, init?: RequestInit) => {
      staleSignal = init?.signal ?? undefined;
      return new Promise<Response>(() => undefined);
    });
    const controller = new TimelineBytePrefetchController({ fetcher, runtime });
    controller.setScope('loaded-timeline');
    expect(controller.start()).toBe(true);
    const surface = new MountedTimelineSurface(
      groups,
      { mode: 'mosaic', width: 900, columns: 4, gap: 12, showDetails: true },
      600,
      controller
    );

    const firstWindow = surface.render(0);
    surface.selectLoaded(100);
    expect(surface.selectedCount).toBe(100);
    const aheadCard = firstWindow.cards.find((card) => card.y >= 600 && card.y < 1200);
    expect(aheadCard).toBeDefined();
    const aheadMounted = surface.mountedCards.find((card) => card.identity.assetID === aheadCard!.identity.assetID)!;
    RuntimeIntersectionObserver.current!.emit(aheadMounted.node, true);
    runtime.runFrame();
    runtime.runIdle(1);
    await Promise.resolve();
    expect(fetcher).toHaveBeenCalledTimes(1);

    const middle = surface.render(surface.layoutHeight / 2);
    expect(surface.mountedCards.length).toBeLessThanOrEqual(TIMELINE_VIRTUAL_MAX_CARDS);
    expect(RuntimeIntersectionObserver.current!.has(aheadMounted.node)).toBe(false);
    runtime.runFrame();
    expect(staleSignal?.aborted).toBe(true);
    expect(surface.selectedCount).toBe(100);
    expect(middle.cards.some((card) => card.identity.assetID === aheadCard!.identity.assetID)).toBe(false);

    const beforeReflow = surface.currentScrollTop;
    const { anchor, nextScrollTop } = surface.reflow(620, 3);
    expect(anchor).not.toBeNull();
    expect(nextScrollTop).not.toBeNull();
    const afterAnchor = findTimelineScrollAnchor(
      buildTimelineVirtualLayout(groups, { mode: 'mosaic', width: 620, columns: 3, gap: 12, showDetails: true }),
      nextScrollTop!
    );
    expect(afterAnchor?.identity).toEqual(anchor?.identity);
    expect(beforeReflow).not.toBe(nextScrollTop);

    const origin = surface.mountedCards.at(-1)?.identity ?? anchor!.identity;
    surface.openReview(origin);
    const displaced = surface.render(Math.max(0, surface.layoutHeight - 600), origin);
    expect(displaced.cards.some((card) => timelineIdentityKey(card.identity) === timelineIdentityKey(origin))).toBe(true);
    expect(surface.currentScrollTop).toBeGreaterThan(nextScrollTop!);
    surface.closeReview();
    expect(surface.focusedKey).toBe(timelineIdentityKey(origin));
    expect(surface.currentScrollTop).toBeLessThan(surface.layoutHeight - 600);
    controller.close();
  });
});
