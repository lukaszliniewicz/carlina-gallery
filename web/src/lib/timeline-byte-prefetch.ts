import { derivativeURL, type GalleryDerivative, type TimelineItem, type TimelineQuery } from './gallery';
import {
  BoundedBytePrefetchController,
  type BoundedBytePrefetchNetwork,
  type BoundedBytePrefetchOptions,
  type BoundedBytePrefetchTarget
} from './bounded-byte-prefetch';
import {
  selectResponsiveCardRenditions,
  type GalleryCardLayout
} from './derivative-renditions';
import type { ThumbnailSize } from './GalleryDisplayControls.svelte';
import type { TimelineFolderContext } from './timeline-query';

export const timelineBytePrefetchItemLimit = 12 * 1024 * 1024;
export const timelineBytePrefetchTotalLimit = 32 * 1024 * 1024;
export const timelineBytePrefetchConcurrency = 2;
export const timelineBytePrefetchCandidateLimit = 32;

export type TimelineBytePrefetchTarget = BoundedBytePrefetchTarget & {
  item: TimelineItem;
};

export type TimelineBytePrefetchCardSnapshot = {
  item: TimelineItem;
  top: number;
  bottom: number;
  left: number;
  width: number;
  currentSrc?: string;
};

export type TimelineBytePrefetchViewport = {
  desiredTargets: TimelineBytePrefetchTarget[];
  protectedKeys: Set<string>;
  activeTargets: TimelineBytePrefetchTarget[];
};

export type TimelineBytePrefetchScope = {
  query: TimelineQuery;
  libraryIDs: readonly string[];
  folderContext: TimelineFolderContext | null;
  albumID?: string;
  placeResultID?: string;
  searchResultID?: string;
  layout: GalleryCardLayout;
  thumbnailSize: ThumbnailSize;
  epoch: number;
};

export type TimelineBytePrefetchRuntime = {
  window?: {
    innerHeight: number;
    devicePixelRatio: number;
    requestAnimationFrame?: (callback: (timestamp: number) => void) => number;
    cancelAnimationFrame?: (handle: number) => void;
    requestIdleCallback?: (callback: (deadline: { timeRemaining: () => number }) => void) => number;
    cancelIdleCallback?: (handle: number) => void;
    addEventListener?: (type: 'scroll' | 'resize', listener: () => void, options?: AddEventListenerOptions) => void;
    removeEventListener?: (type: 'scroll' | 'resize', listener: () => void, options?: AddEventListenerOptions) => void;
  };
  document?: {
    hidden: boolean;
    addEventListener?: (type: 'visibilitychange', listener: () => void) => void;
    removeEventListener?: (type: 'visibilitychange', listener: () => void) => void;
  };
  IntersectionObserver?: new (
    callback: (entries: readonly { target: Element; isIntersecting: boolean }[]) => void,
    options?: { rootMargin?: string }
  ) => {
    observe: (target: Element) => void;
    unobserve: (target: Element) => void;
    disconnect: () => void;
  };
  ResizeObserver?: new (callback: () => void) => {
    observe: (target: Element) => void;
    unobserve: (target: Element) => void;
    disconnect: () => void;
  };
};

export type TimelineBytePrefetchOptions = {
  fetcher?: BoundedBytePrefetchOptions['fetcher'];
  createObjectURL?: BoundedBytePrefetchOptions['createObjectURL'];
  revokeObjectURL?: BoundedBytePrefetchOptions['revokeObjectURL'];
  network?: BoundedBytePrefetchNetwork;
  onchange?: BoundedBytePrefetchOptions['onchange'];
  onpause?: BoundedBytePrefetchOptions['onpause'];
  runtime?: TimelineBytePrefetchRuntime;
};

/**
 * Select the one exact v3 derivative the card would use for byte prefetch.
 * Responsive candidates stay within the card's geometry family; this helper
 * never broadens a card into screen, zoom, IIIF, or original pixels.
 */
export function selectTimelineBytePrefetchTarget(
  item: TimelineItem,
  layout: GalleryCardLayout,
  thumbnailSize: ThumbnailSize,
  card: Partial<Pick<TimelineBytePrefetchCardSnapshot, 'width' | 'currentSrc'>> = {},
  devicePixelRatio = 1
): TimelineBytePrefetchTarget | null {
  if (item.derivative_negotiation?.policy_version !== 3) return null;
  const renditions = selectResponsiveCardRenditions(item, layout, thumbnailSize);
  const candidates = renditions.derivatives.filter((candidate) => isTimelineByteSizeAdmissible(candidate.bytes));
  if (!candidates.length) return null;

  const currentSrc = card.currentSrc?.trim();
  const current = currentSrc
    ? candidates.find((candidate) => sameURL(derivativeURL(candidate.id), currentSrc))
    : undefined;
  const selected = current ?? selectByDisplayedWidth(candidates, renditions.formats, card.width, devicePixelRatio);
  return selected ? timelineBytePrefetchTarget(item, selected) : null;
}

export function timelineBytePrefetchKey(
  item: Pick<TimelineItem, 'asset_id' | 'revision_id'>,
  derivative: Pick<GalleryDerivative, 'id'>
): string {
  return `${item.asset_id}\u0000${item.revision_id}\u0000${derivative.id}`;
}

export function isTimelineByteSizeAdmissible(bytes: number): boolean {
  return Number.isSafeInteger(bytes) && bytes > 0 && bytes <= timelineBytePrefetchItemLimit;
}

function timelineBytePrefetchTarget(item: TimelineItem, derivative: GalleryDerivative): TimelineBytePrefetchTarget {
  return {
    item,
    derivative,
    key: timelineBytePrefetchKey(item, derivative),
    url: derivativeURL(derivative.id),
    expectedBytes: derivative.bytes
  };
}

function selectByDisplayedWidth(
  candidates: readonly GalleryDerivative[],
  formats: readonly GalleryDerivative['format'][],
  cardWidth: number | undefined,
  devicePixelRatio: number
): GalleryDerivative | null {
  const width = Number.isFinite(cardWidth) && cardWidth! > 0 && Number.isFinite(devicePixelRatio) && devicePixelRatio > 0
    ? cardWidth! * devicePixelRatio
    : 0;
  for (const format of formats) {
    const group = candidates
      .filter((candidate) => candidate.format === format && Number.isFinite(candidate.width) && candidate.width > 0)
      .sort((left, right) => left.width - right.width || left.id.localeCompare(right.id));
    if (!group.length) continue;
    return group.find((candidate) => candidate.width >= width) ?? group.at(-1)!;
  }
  return null;
}

function sameURL(candidate: string, actual: string): boolean {
  try {
    const base = typeof document !== 'undefined' ? document.baseURI : 'http://carlina.invalid/';
    return new URL(candidate, base).href === new URL(actual, base).href;
  } catch {
    return candidate === actual;
  }
}

/** Build the exact protected/one-viewport-ahead projection from nearby cards. */
export function buildTimelineBytePrefetchViewport(
  cards: readonly TimelineBytePrefetchCardSnapshot[],
  viewportHeight: number,
  layout: GalleryCardLayout,
  thumbnailSize: ThumbnailSize,
  devicePixelRatio = 1
): TimelineBytePrefetchViewport {
  const protectedKeys = new Set<string>();
  const ahead: Array<{ target: TimelineBytePrefetchTarget; top: number; left: number }> = [];
  const activeTargets: TimelineBytePrefetchTarget[] = [];
  const activeKeys = new Set<string>();
  for (const card of cards) {
    const visible = card.bottom > 0 && card.top < viewportHeight;
    const inAheadViewport = card.bottom > viewportHeight && card.top < viewportHeight * 2;
    const target = selectTimelineBytePrefetchTarget(card.item, layout, thumbnailSize, card, devicePixelRatio);
    if (!target) continue;
    if (visible || inAheadViewport) {
      if (!activeKeys.has(target.key)) activeTargets.push(target);
      activeKeys.add(target.key);
    }
    if (visible) protectedKeys.add(target.key);
    else if (inAheadViewport) ahead.push({ target, top: card.top, left: card.left });
  }
  ahead.sort((left, right) => left.top - right.top || left.left - right.left || left.target.key.localeCompare(right.target.key));
  const desiredTargets: TimelineBytePrefetchTarget[] = [];
  const seen = new Set<string>();
  for (const candidate of ahead) {
    if (seen.has(candidate.target.key)) continue;
    seen.add(candidate.target.key);
    desiredTargets.push(candidate.target);
    if (desiredTargets.length >= timelineBytePrefetchCandidateLimit) break;
  }
  return { desiredTargets, protectedKeys, activeTargets };
}

export function timelineBytePrefetchScopeSignature(scope: TimelineBytePrefetchScope): string {
  const query = {
    ...scope.query,
    libraryIDs: scope.query.libraryIDs ? [...scope.query.libraryIDs].sort() : undefined
  };
  return JSON.stringify(canonicalize({
    query,
    libraryIDs: [...scope.libraryIDs].sort(),
    folderContext: scope.folderContext,
    albumID: scope.albumID ?? '',
    placeResultID: scope.placeResultID ?? '',
    searchResultID: scope.searchResultID ?? '',
    layout: scope.layout,
    thumbnailSize: scope.thumbnailSize,
    epoch: scope.epoch
  }));
}

function canonicalize(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(canonicalize);
  if (!value || typeof value !== 'object') return value;
  return Object.fromEntries(
    Object.entries(value as Record<string, unknown>)
      .sort(([left], [right]) => left.localeCompare(right))
      .map(([key, nested]) => [key, canonicalize(nested)])
  );
}

type RegisteredCard = { item: TimelineItem; node: HTMLElement };

/**
 * Timeline's manual/idle coordinator. It owns only browser observation and
 * scheduling; the generic controller owns bytes, authorization, and eviction.
 */
export class TimelineBytePrefetchController {
  private readonly runtimeWindow: NonNullable<TimelineBytePrefetchRuntime['window']> | null;
  private readonly runtimeDocument: NonNullable<TimelineBytePrefetchRuntime['document']> | null;
  private readonly runtimeObserver: TimelineBytePrefetchRuntime['IntersectionObserver'] | undefined;
  private readonly runtimeResizeObserver: TimelineBytePrefetchRuntime['ResizeObserver'] | undefined;
  private readonly core: BoundedBytePrefetchController<TimelineBytePrefetchTarget>;
  private readonly cards = new Map<HTMLElement, RegisteredCard>();
  private readonly nearbyNodes = new Set<HTMLElement>();
  private observer: InstanceType<NonNullable<TimelineBytePrefetchRuntime['IntersectionObserver']>> | null = null;
  private resizeObserver: InstanceType<NonNullable<TimelineBytePrefetchRuntime['ResizeObserver']>> | null = null;
  private animationFrame: number | null = null;
  private idleCallback: number | null = null;
  private started = false;
  private unsupported = false;
  private observationAttached = false;
  private enabled = true;
  private reviewOpen = false;
  private scope = '';
  private readonly onpause?: TimelineBytePrefetchOptions['onpause'];
  private readonly onchange?: TimelineBytePrefetchOptions['onchange'];
  private cachedObjectURLs: ReadonlyMap<string, string> = new Map();
  private activeDerivativeIDs = new Set<string>();

  constructor(options: TimelineBytePrefetchOptions = {}) {
    const runtimeWindow = options.runtime?.window ?? (typeof window !== 'undefined' ? window : undefined);
    const runtimeDocument = options.runtime?.document ?? (typeof document !== 'undefined' ? document : undefined);
    this.runtimeWindow = runtimeWindow ?? null;
    this.runtimeDocument = runtimeDocument ?? null;
    this.runtimeObserver = options.runtime?.IntersectionObserver ??
      (typeof IntersectionObserver !== 'undefined' ? IntersectionObserver : undefined);
    this.runtimeResizeObserver = options.runtime?.ResizeObserver ??
      (typeof ResizeObserver !== 'undefined' ? ResizeObserver : undefined);
    this.onpause = options.onpause;
    this.onchange = options.onchange;
    this.core = new BoundedBytePrefetchController<TimelineBytePrefetchTarget>({
      itemLimitBytes: timelineBytePrefetchItemLimit,
      totalLimitBytes: timelineBytePrefetchTotalLimit,
      concurrency: timelineBytePrefetchConcurrency,
      autoStart: false,
      lowPriority: true,
      fetcher: options.fetcher,
      createObjectURL: options.createObjectURL,
      revokeObjectURL: options.revokeObjectURL,
      network: options.network,
      onchange: (objectURLs) => {
        this.cachedObjectURLs = objectURLs;
        this.publishActiveObjectURLs();
      },
      onpause: (reason) => this.onpause?.(reason),
      onneedswork: () => this.scheduleIdle()
    });
  }

  start(): boolean {
    if (this.started) return !this.unsupported;
    this.started = true;
    if (!this.runtimeWindow || !this.runtimeDocument || !this.runtimeObserver || !this.runtimeResizeObserver ||
      typeof this.runtimeWindow.requestAnimationFrame !== 'function' ||
      typeof this.runtimeWindow.cancelAnimationFrame !== 'function' ||
      typeof this.runtimeWindow.requestIdleCallback !== 'function' ||
      typeof this.runtimeWindow.cancelIdleCallback !== 'function') {
      this.unsupported = true;
      return false;
    }
    this.attachObservation();
    this.core.startNetworkMonitoring();
    if (this.runtimeDocument.hidden || !this.enabled || this.reviewOpen) this.suspend();
    else this.scheduleGeometry();
    return true;
  }

  private attachObservation(): void {
    if (this.observationAttached || !this.runtimeWindow || !this.runtimeDocument || !this.runtimeObserver) return;
    this.observer = new this.runtimeObserver(
      (entries) => {
        for (const entry of entries) {
          const node = entry.target as HTMLElement;
          if (entry.isIntersecting) this.nearbyNodes.add(node);
          else this.nearbyNodes.delete(node);
        }
        this.scheduleGeometry();
      },
      { rootMargin: '0px 0px 100% 0px' }
    );
    const ResizeObserverConstructor = this.runtimeResizeObserver;
    if (!ResizeObserverConstructor) return;
    this.resizeObserver = new ResizeObserverConstructor(() => this.scheduleGeometry());
    for (const node of this.cards.keys()) {
      this.observer.observe(node);
      this.resizeObserver.observe(node);
    }
    const onViewportChange = () => this.scheduleGeometry();
    this.runtimeWindow.addEventListener?.('scroll', onViewportChange, { passive: true });
    this.runtimeWindow.addEventListener?.('resize', onViewportChange);
    const onVisibilityChange = () => {
      if (this.runtimeDocument?.hidden) this.suspend();
      else this.resume();
    };
    this.runtimeDocument.addEventListener?.('visibilitychange', onVisibilityChange);
    this.removeListeners = () => {
      this.runtimeWindow?.removeEventListener?.('scroll', onViewportChange, { passive: true });
      this.runtimeWindow?.removeEventListener?.('resize', onViewportChange);
      this.runtimeDocument?.removeEventListener?.('visibilitychange', onVisibilityChange);
    };
    this.observationAttached = true;
  }

  private detachObservation(): void {
    if (!this.observationAttached) return;
    this.removeListeners?.();
    this.removeListeners = null;
    this.observer?.disconnect();
    this.observer = null;
    this.resizeObserver?.disconnect();
    this.resizeObserver = null;
    this.nearbyNodes.clear();
    this.observationAttached = false;
  }

  private removeListeners: (() => void) | null = null;

  register(node: HTMLElement, item: TimelineItem): { update: (nextItem: TimelineItem) => void; destroy: () => void } {
    this.cards.set(node, { node, item });
    if (this.started && !this.unsupported) {
      this.observer?.observe(node);
      this.resizeObserver?.observe(node);
    }
    return {
      update: (nextItem) => {
        const current = this.cards.get(node);
        if (current) current.item = nextItem;
        this.scheduleGeometry();
      },
      destroy: () => {
        this.cards.delete(node);
        this.nearbyNodes.delete(node);
        this.observer?.unobserve(node);
        this.resizeObserver?.unobserve(node);
        this.scheduleGeometry();
      }
    };
  }

  setScope(scope: string): void {
    if (scope === this.scope) return;
    this.scope = scope;
    this.cancelScheduled();
    this.detachObservation();
    this.setActiveDerivativeIDs(new Set());
    this.core.clear();
    if (this.canSpeculate()) {
      this.attachObservation();
      this.scheduleGeometry();
    }
  }

  setEnabled(enabled: boolean): void {
    if (this.enabled === enabled) return;
    this.enabled = enabled;
    if (!enabled) {
      this.suspend();
      return;
    }
    this.resume();
  }

  setReviewOpen(open: boolean): void {
    if (this.reviewOpen === open) return;
    this.reviewOpen = open;
    if (open) this.suspend();
    else this.resume();
  }

  close(): void {
    this.cancelScheduled();
    this.detachObservation();
    this.cards.clear();
    this.nearbyNodes.clear();
    this.setActiveDerivativeIDs(new Set());
    this.core.close();
    this.started = true;
  }

  private canSpeculate(): boolean {
    return this.started && !this.unsupported && this.enabled && !this.reviewOpen &&
      !this.runtimeDocument?.hidden;
  }

  private suspend(): void {
    this.cancelScheduled();
    this.detachObservation();
    this.setActiveDerivativeIDs(new Set());
    this.core.clear();
    this.core.setEnabled(false);
  }

  private resume(): void {
    if (!this.enabled || this.reviewOpen || this.runtimeDocument?.hidden || this.unsupported) return;
    this.core.setEnabled(true);
    this.attachObservation();
    this.scheduleGeometry();
  }

  private scheduleGeometry(): void {
    if (!this.canSpeculate() || this.animationFrame !== null) return;
    this.animationFrame = this.runtimeWindow!.requestAnimationFrame!(() => {
      this.animationFrame = null;
      if (!this.canSpeculate()) return;
      const viewportHeight = this.runtimeWindow!.innerHeight;
      const dpr = this.runtimeWindow!.devicePixelRatio || 1;
      const cards: TimelineBytePrefetchCardSnapshot[] = [];
      for (const node of this.nearbyNodes) {
        const registered = this.cards.get(node);
        if (!registered) continue;
        const rect = node.getBoundingClientRect();
        const image = node.querySelector('img');
        cards.push({
          item: registered.item,
          top: rect.top,
          bottom: rect.bottom,
          left: rect.left,
          width: rect.width,
          // `src` is merely the fallback candidate for an unloaded responsive
          // image. Only `currentSrc` proves what the browser actually selected.
          currentSrc: image?.currentSrc || undefined
        });
      }
      const viewport = buildTimelineBytePrefetchViewport(
        cards,
        viewportHeight,
        this.currentLayout,
        this.currentThumbnailSize,
        dpr
      );
      this.setActiveDerivativeIDs(new Set(viewport.activeTargets.map((target) => target.derivative.id)));
      this.core.updateDesired(viewport.desiredTargets, viewport.protectedKeys);
    });
  }

  private setActiveDerivativeIDs(ids: Set<string>): void {
    this.activeDerivativeIDs = ids;
    this.publishActiveObjectURLs();
  }

  /** Publish blobs only for each nearby card's current exact responsive target. */
  private publishActiveObjectURLs(): void {
    const projected = new Map<string, string>();
    for (const id of this.activeDerivativeIDs) {
      const objectURL = this.cachedObjectURLs.get(id);
      if (objectURL) projected.set(id, objectURL);
    }
    this.onchange?.(projected);
  }

  private currentLayout: GalleryCardLayout = 'mosaic';
  private currentThumbnailSize: ThumbnailSize = 'comfortable';

  setDisplay(layout: GalleryCardLayout, thumbnailSize: ThumbnailSize): void {
    if (this.currentLayout === layout && this.currentThumbnailSize === thumbnailSize) return;
    this.currentLayout = layout;
    this.currentThumbnailSize = thumbnailSize;
    if (this.canSpeculate()) this.scheduleGeometry();
  }

  private scheduleIdle(): void {
    if (!this.canSpeculate() || this.idleCallback !== null) return;
    this.idleCallback = this.runtimeWindow!.requestIdleCallback!((deadline) => {
      this.idleCallback = null;
      if (!this.canSpeculate()) return;
      if (deadline.timeRemaining() <= 0) {
        this.scheduleIdle();
        return;
      }
      this.core.startAvailable();
    });
  }

  private cancelScheduled(): void {
    if (this.animationFrame !== null) {
      this.runtimeWindow?.cancelAnimationFrame?.(this.animationFrame);
      this.animationFrame = null;
    }
    if (this.idleCallback !== null) {
      this.runtimeWindow?.cancelIdleCallback?.(this.idleCallback);
      this.idleCallback = null;
    }
  }
}
