export const REVIEW_FILMSTRIP_ITEM_WIDTH = 64;
export const REVIEW_FILMSTRIP_GAP = 8;
export const REVIEW_FILMSTRIP_OVERSCAN = 3;
export const REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS = 64;
export const REVIEW_FILMSTRIP_SIDE_MEDIA_QUERY = '(min-width: 1181px)';
export const REVIEW_FILMSTRIP_SIDE_ITEM_WIDTH = 96;
export const REVIEW_FILMSTRIP_SIDE_ITEM_HEIGHT = 64;
export const REVIEW_FILMSTRIP_SIDE_GAP = 8;

export type ReviewFilmstripPosition = 'bottom' | 'side';

export type ReviewFilmstripWindow = {
  startIndex: number;
  endIndex: number;
  activeIndex: number;
  activeOutsideWindow: boolean;
  renderedCount: number;
  beforeWidth: number;
  afterWidth: number;
  totalWidth: number;
};

export type ReviewFilmstripWindowOptions = {
  itemWidth?: number;
  gap?: number;
  overscan?: number;
  maxRenderedItems?: number;
};

export type ReviewFilmstripVerticalWindowOptions = Omit<ReviewFilmstripWindowOptions, 'itemWidth'> & {
  itemHeight?: number;
};

type ReviewFilmstripExtentWindow = {
  startIndex: number;
  endIndex: number;
  activeIndex: number;
  activeOutsideWindow: boolean;
  renderedCount: number;
  beforeExtent: number;
  afterExtent: number;
  totalExtent: number;
};

function nonNegativeInteger(value: number, fallback: number): number {
  return Number.isFinite(value) && value >= 0 ? Math.floor(value) : fallback;
}

function positiveFinite(value: number, fallback: number): number {
  return Number.isFinite(value) && value > 0 ? value : fallback;
}

export function normalizeReviewFilmstripIndex(index: number, itemCount: number): number {
  const count = nonNegativeInteger(itemCount, 0);
  if (count === 0) return -1;
  const candidate = Number.isInteger(index) ? index : 0;
  return Math.min(Math.max(candidate, 0), count - 1);
}

export function reviewFilmstripTotalWidth(
  itemCount: number,
  itemWidth = REVIEW_FILMSTRIP_ITEM_WIDTH,
  gap = REVIEW_FILMSTRIP_GAP
): number {
  const count = nonNegativeInteger(itemCount, 0);
  const width = positiveFinite(itemWidth, REVIEW_FILMSTRIP_ITEM_WIDTH);
  const spacing = nonNegativeInteger(gap, REVIEW_FILMSTRIP_GAP);
  return count === 0 ? 0 : count * width + Math.max(0, count - 1) * spacing;
}


function calculateReviewFilmstripExtentWindow(
  itemCount: number,
  viewportExtent: number,
  scrollOffset: number,
  selectedIndex: number,
  itemExtent: number,
  gap: number,
  overscan: number,
  maxRenderedItems: number
): ReviewFilmstripExtentWindow {
  const count = nonNegativeInteger(itemCount, 0);
  const extent = positiveFinite(itemExtent, REVIEW_FILMSTRIP_ITEM_WIDTH);
  const spacing = nonNegativeInteger(gap, REVIEW_FILMSTRIP_GAP);
  const safeOverscan = nonNegativeInteger(overscan, REVIEW_FILMSTRIP_OVERSCAN);
  // Two buttons are the minimum useful bound: one visible viewport item and
  // one disjoint active item when selection is elsewhere.
  const maximum = Math.max(2, nonNegativeInteger(maxRenderedItems, REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS));
  const totalExtent = reviewFilmstripTotalWidth(count, extent, spacing);
  if (count === 0) {
    return {
      startIndex: 0,
      endIndex: -1,
      activeIndex: -1,
      activeOutsideWindow: false,
      renderedCount: 0,
      beforeExtent: 0,
      afterExtent: 0,
      totalExtent: 0
    };
  }

  const stride = extent + spacing;
  const safeViewportExtent = positiveFinite(viewportExtent, extent);
  const safeScrollOffset = nonNegativeInteger(scrollOffset, 0);
  const safeSelectedIndex = normalizeReviewFilmstripIndex(selectedIndex, count);
  const firstVisible = Math.min(count - 1, Math.floor(safeScrollOffset / stride));
  const lastVisible = Math.min(
    count - 1,
    Math.max(firstVisible, Math.ceil((safeScrollOffset + safeViewportExtent) / stride) - 1)
  );
  let startIndex = Math.max(0, firstVisible - safeOverscan);
  let endIndex = Math.min(count - 1, lastVisible + safeOverscan);

  const visibleCount = endIndex - startIndex + 1;
  const activeOutsideWindow = safeSelectedIndex < startIndex || safeSelectedIndex > endIndex;
  const visibleMaximum = activeOutsideWindow ? Math.max(1, maximum - 1) : maximum;
  if (visibleCount > visibleMaximum) {
    endIndex = startIndex + visibleMaximum - 1;
    if (endIndex >= count) {
      endIndex = count - 1;
      startIndex = Math.max(0, endIndex - visibleMaximum + 1);
    }
  }

  // Manual scrolling owns the contiguous viewport range. When the active
  // item is elsewhere, the component mounts it as one disjoint extra item so
  // selection reveal remains possible without replacing the viewport window.
  const activeIsOutside = safeSelectedIndex < startIndex || safeSelectedIndex > endIndex;
  if (activeIsOutside && endIndex - startIndex + 1 > Math.max(1, maximum - 1)) {
    endIndex = startIndex + Math.max(1, maximum - 1) - 1;
    if (endIndex >= count) {
      endIndex = count - 1;
      startIndex = Math.max(0, endIndex - Math.max(1, maximum - 1) + 1);
    }
  }

  const activeOutside = safeSelectedIndex < startIndex || safeSelectedIndex > endIndex;
  const renderedCount = endIndex - startIndex + 1 + (activeOutside ? 1 : 0);
  const beforeExtent = startIndex * stride;
  const endOffset = endIndex * stride + extent;
  const afterExtent = Math.max(0, totalExtent - endOffset);
  return {
    startIndex,
    endIndex,
    activeIndex: safeSelectedIndex,
    activeOutsideWindow: activeOutside,
    renderedCount,
    beforeExtent,
    afterExtent,
    totalExtent
  };
}

export function calculateReviewFilmstripWindow(
  itemCount: number,
  viewportWidth: number,
  scrollLeft: number,
  selectedIndex: number,
  options: ReviewFilmstripWindowOptions = {}
): ReviewFilmstripWindow {
  const itemWidth = positiveFinite(options.itemWidth ?? REVIEW_FILMSTRIP_ITEM_WIDTH, REVIEW_FILMSTRIP_ITEM_WIDTH);
  const gap = nonNegativeInteger(options.gap ?? REVIEW_FILMSTRIP_GAP, REVIEW_FILMSTRIP_GAP);
  const overscan = nonNegativeInteger(options.overscan ?? REVIEW_FILMSTRIP_OVERSCAN, REVIEW_FILMSTRIP_OVERSCAN);
  const maximum = Math.max(2, nonNegativeInteger(options.maxRenderedItems ?? REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS, REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS));
  const window = calculateReviewFilmstripExtentWindow(
    itemCount,
    viewportWidth,
    scrollLeft,
    selectedIndex,
    itemWidth,
    gap,
    overscan,
    maximum
  );
  return {
    startIndex: window.startIndex,
    endIndex: window.endIndex,
    activeIndex: window.activeIndex,
    activeOutsideWindow: window.activeOutsideWindow,
    renderedCount: window.renderedCount,
    beforeWidth: window.beforeExtent,
    afterWidth: window.afterExtent,
    totalWidth: window.totalExtent
  };
}

export type ReviewFilmstripVerticalWindow = Omit<ReviewFilmstripWindow, 'beforeWidth' | 'afterWidth' | 'totalWidth'> & {
  beforeHeight: number;
  afterHeight: number;
  totalHeight: number;
};

export function calculateReviewFilmstripVerticalWindow(
  itemCount: number,
  viewportHeight: number,
  scrollTop: number,
  selectedIndex: number,
  options: ReviewFilmstripVerticalWindowOptions = {}
): ReviewFilmstripVerticalWindow {
  const itemHeight = positiveFinite(options.itemHeight ?? REVIEW_FILMSTRIP_SIDE_ITEM_HEIGHT, REVIEW_FILMSTRIP_SIDE_ITEM_HEIGHT);
  const gap = nonNegativeInteger(options.gap ?? REVIEW_FILMSTRIP_SIDE_GAP, REVIEW_FILMSTRIP_SIDE_GAP);
  const overscan = nonNegativeInteger(options.overscan ?? REVIEW_FILMSTRIP_OVERSCAN, REVIEW_FILMSTRIP_OVERSCAN);
  const maximum = Math.max(2, nonNegativeInteger(options.maxRenderedItems ?? REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS, REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS));
  const window = calculateReviewFilmstripExtentWindow(
    itemCount,
    viewportHeight,
    scrollTop,
    selectedIndex,
    itemHeight,
    gap,
    overscan,
    maximum
  );
  return {
    startIndex: window.startIndex,
    endIndex: window.endIndex,
    activeIndex: window.activeIndex,
    activeOutsideWindow: window.activeOutsideWindow,
    renderedCount: window.renderedCount,
    beforeHeight: window.beforeExtent,
    afterHeight: window.afterExtent,
    totalHeight: window.totalExtent
  };
}
