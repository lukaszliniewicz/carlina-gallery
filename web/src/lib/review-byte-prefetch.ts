import { derivativeURL, type GalleryDerivative, type TimelineItem } from './gallery';
import {
  BoundedBytePrefetchController,
  isBoundedBytePrefetchNetworkAllowed,
  type BoundedBytePrefetchNetwork,
  type BoundedBytePrefetchOptions,
  type BoundedBytePrefetchTarget
} from './bounded-byte-prefetch';

/** The browser byte cache is deliberately small and independent of durable preparation. */
export const reviewBytePrefetchItemLimit = 12 * 1024 * 1024;
export const reviewBytePrefetchTotalLimit = 32 * 1024 * 1024;

export type ReviewBytePrefetchTarget = BoundedBytePrefetchTarget & {
  item: TimelineItem;
};

export type ReviewBytePrefetchNetwork = BoundedBytePrefetchNetwork;

export type ReviewBytePrefetchOptions = {
  fetcher?: BoundedBytePrefetchOptions['fetcher'];
  createObjectURL?: BoundedBytePrefetchOptions['createObjectURL'];
  revokeObjectURL?: BoundedBytePrefetchOptions['revokeObjectURL'];
  network?: ReviewBytePrefetchNetwork;
  /** Test/embedding seam: may lower, but never raise, the fixed session budget. */
  totalLimitBytes?: number;
  onchange?: BoundedBytePrefetchOptions['onchange'];
  onpause?: BoundedBytePrefetchOptions['onpause'];
};

/**
 * Selects the exact three nearby Review candidates. The item list is the loaded
 * Review set, not a Timeline query, and all policy/format decisions come from
 * each item's v3 negotiation projection.
 */
export function selectAdjacentReviewBytePrefetches(
  items: readonly TimelineItem[],
  selectedIndex: number
): ReviewBytePrefetchTarget[] {
  if (!Number.isInteger(selectedIndex) || selectedIndex < 0 || selectedIndex >= items.length) return [];

  const targets: ReviewBytePrefetchTarget[] = [];
  for (const index of [selectedIndex - 1, selectedIndex + 1, selectedIndex + 2]) {
    const item = items[index];
    const target = item ? selectReviewLightboxTarget(item) : null;
    if (target) targets.push(target);
  }
  return targets;
}

/** Select the first ready browsing-format v3 lightbox derivative. */
export function selectReviewLightboxTarget(item: TimelineItem): ReviewBytePrefetchTarget | null {
  if (item.derivative_negotiation?.policy_version !== 3) return null;
  const derivative = item.derivative_negotiation.browsing_formats
    .map((format) => item.derivatives.find((candidate) => candidate.recipe === 'lightbox' && candidate.format === format))
    .find((candidate): candidate is GalleryDerivative => candidate !== undefined);
  if (!derivative || !isAdmissibleByteSize(derivative.bytes)) return null;
  return {
    item,
    derivative,
    key: reviewBytePrefetchKey(item, derivative),
    url: derivativeURL(derivative.id),
    expectedBytes: derivative.bytes
  };
}

export function reviewBytePrefetchKey(
  item: Pick<TimelineItem, 'asset_id' | 'revision_id'>,
  derivative: Pick<GalleryDerivative, 'id'>
): string {
  return `${item.asset_id}\u0000${item.revision_id}\u0000${derivative.id}`;
}

export function isAdmissibleByteSize(bytes: number): boolean {
  return Number.isSafeInteger(bytes) && bytes > 0 && bytes <= reviewBytePrefetchItemLimit;
}

export function isReviewBytePrefetchNetworkAllowed(network: ReviewBytePrefetchNetwork = {}): boolean {
  return isBoundedBytePrefetchNetworkAllowed(network);
}

/**
 * Fixed-policy Review wrapper around the reusable bounded byte-transfer core.
 * Review remains one previous/two next, one transfer at a time, lightbox-only.
 */
export class ReviewBytePrefetchController {
  private readonly core: BoundedBytePrefetchController<ReviewBytePrefetchTarget>;

  constructor(options: ReviewBytePrefetchOptions = {}) {
    const totalLimitBytes = options.totalLimitBytes ?? reviewBytePrefetchTotalLimit;
    if (!Number.isSafeInteger(totalLimitBytes) || totalLimitBytes <= 0 || totalLimitBytes > reviewBytePrefetchTotalLimit) {
      throw new Error('Review byte-prefetch total limit is outside the supported bound');
    }
    this.core = new BoundedBytePrefetchController<ReviewBytePrefetchTarget>({
      itemLimitBytes: reviewBytePrefetchItemLimit,
      totalLimitBytes,
      concurrency: 1,
      autoStart: true,
      fetcher: options.fetcher,
      createObjectURL: options.createObjectURL,
      revokeObjectURL: options.revokeObjectURL,
      network: options.network,
      onchange: options.onchange,
      onpause: options.onpause
    });
  }

  /** Update the loaded Review scope and protect the visible item's rendition. */
  update(items: readonly TimelineItem[], selectedIndex: number): void {
    const current = items[selectedIndex];
    const visible = current ? selectReviewLightboxTarget(current) : null;
    if (visible) this.core.touch(visible.key);
    this.core.updateDesired(
      selectAdjacentReviewBytePrefetches(items, selectedIndex),
      visible ? new Set([visible.key]) : new Set()
    );
  }

  setEnabled(enabled: boolean): void {
    this.core.setEnabled(enabled);
  }

  setNetwork(network: ReviewBytePrefetchNetwork): void {
    this.core.setNetwork(network);
  }

  startNetworkMonitoring(): void {
    this.core.startNetworkMonitoring();
  }

  pauseForAuthorization(): void {
    this.core.pauseForAuthorization();
  }

  /** Return the cached URL only for the exact asset/revision/derivative tuple. */
  objectURLFor(item: Pick<TimelineItem, 'asset_id' | 'revision_id'>, derivative: GalleryDerivative): string | null {
    return this.core.objectURLForKey(reviewBytePrefetchKey(item, derivative));
  }

  /** A stable projection for DerivativeRendition's exact-id override contract. */
  objectURLs(): ReadonlyMap<string, string> {
    return this.core.objectURLs();
  }

  clear(): void {
    this.core.clear();
  }

  close(): void {
    this.core.close();
  }
}
