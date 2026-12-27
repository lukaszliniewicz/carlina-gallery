import { describe, expect, it } from 'vitest';

import {
  calculateReviewFilmstripWindow,
  calculateReviewFilmstripVerticalWindow,
  REVIEW_FILMSTRIP_GAP,
  REVIEW_FILMSTRIP_ITEM_WIDTH,
  REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS,
  REVIEW_FILMSTRIP_OVERSCAN,
  reviewFilmstripTotalWidth
} from './review-filmstrip';

describe('review filmstrip window arithmetic', () => {
  it('returns an empty geometry for an empty loaded set', () => {
    expect(calculateReviewFilmstripWindow(0, 400, 0, 0)).toEqual({
      startIndex: 0,
      endIndex: -1,
      activeIndex: -1,
      activeOutsideWindow: false,
      renderedCount: 0,
      beforeWidth: 0,
      afterWidth: 0,
      totalWidth: 0
    });
  });

  it('keeps every item in a small loaded set and computes complete width', () => {
    const window = calculateReviewFilmstripWindow(2, 400, 0, 1);
    expect(window.startIndex).toBe(0);
    expect(window.endIndex).toBe(1);
    expect(window.renderedCount).toBe(2);
    expect(window.beforeWidth).toBe(0);
    expect(window.afterWidth).toBe(0);
    expect(window.totalWidth).toBe(reviewFilmstripTotalWidth(2));
  });

  it('includes the first item with overscan and no negative spacer', () => {
    const window = calculateReviewFilmstripWindow(100, 216, 0, 0);
    expect(window.startIndex).toBe(0);
    expect(window.endIndex).toBeGreaterThanOrEqual(REVIEW_FILMSTRIP_OVERSCAN);
    expect(window.beforeWidth).toBe(0);
    expect(window.afterWidth).toBeGreaterThan(0);
  });

  it('includes the selected middle item after scrolling', () => {
    const window = calculateReviewFilmstripWindow(100, 216, 10 * 72, 10);
    expect(window.startIndex).toBeLessThanOrEqual(10);
    expect(window.endIndex).toBeGreaterThanOrEqual(10);
    expect(window.beforeWidth).toBe(window.startIndex * (REVIEW_FILMSTRIP_ITEM_WIDTH + REVIEW_FILMSTRIP_GAP));
    expect(window.afterWidth).toBeGreaterThan(0);
  });

  it('includes the last selected item and keeps the trailing spacer exact', () => {
    const window = calculateReviewFilmstripWindow(100, 216, 99 * 72, 99);
    expect(window.endIndex).toBe(99);
    expect(window.startIndex).toBeLessThanOrEqual(99);
    expect(window.afterWidth).toBe(0);
    expect(window.totalWidth).toBe(
      window.beforeWidth +
      window.renderedCount * REVIEW_FILMSTRIP_ITEM_WIDTH +
      (window.renderedCount - 1) * REVIEW_FILMSTRIP_GAP +
      window.afterWidth
    );
  });

  it('normalizes invalid dimensions and caps rendered items', () => {
    const window = calculateReviewFilmstripWindow(1000, 2000, -50, 0, {
      itemWidth: Number.NaN,
      gap: -4,
      overscan: Number.POSITIVE_INFINITY,
      maxRenderedItems: 12
    });
    expect(window.startIndex).toBe(0);
    expect(window.endIndex).toBe(11);
    expect(window.renderedCount).toBe(12);
    expect(window.renderedCount).toBeLessThanOrEqual(12);
    expect(window.renderedCount).toBeLessThanOrEqual(REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS);
  });

  it('keeps a far manually scrolled viewport and mounts the active first item disjointly', () => {
    const window = calculateReviewFilmstripWindow(1000, 216, 500 * 72, 0);
    expect(window.startIndex).toBe(497);
    expect(window.endIndex).toBe(505);
    expect(window.activeIndex).toBe(0);
    expect(window.activeOutsideWindow).toBe(true);
    expect(window.renderedCount).toBe(window.endIndex - window.startIndex + 2);
    expect(window.renderedCount).toBeLessThanOrEqual(REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS);
    expect(window.beforeWidth).toBeGreaterThan(0);
    expect(window.afterWidth).toBeGreaterThan(0);
  });

  it('keeps the far-left viewport and mounts the active last item disjointly', () => {
    const window = calculateReviewFilmstripWindow(1000, 216, 0, 999);
    expect(window.startIndex).toBe(0);
    expect(window.endIndex).toBe(5);
    expect(window.activeIndex).toBe(999);
    expect(window.activeOutsideWindow).toBe(true);
    expect(window.renderedCount).toBe(window.endIndex - window.startIndex + 2);
    expect(window.renderedCount).toBeLessThanOrEqual(REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS);
    expect(window.beforeWidth).toBe(0);
    expect(window.afterWidth).toBeGreaterThan(0);
  });

  it('keeps the far-right viewport and mounts the active first item disjointly', () => {
    const window = calculateReviewFilmstripWindow(1000, 216, 999 * 72, 0);
    expect(window.startIndex).toBe(996);
    expect(window.endIndex).toBe(999);
    expect(window.activeIndex).toBe(0);
    expect(window.activeOutsideWindow).toBe(true);
    expect(window.renderedCount).toBe(window.endIndex - window.startIndex + 2);
    expect(window.renderedCount).toBeLessThanOrEqual(REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS);
    expect(window.beforeWidth).toBeGreaterThan(0);
    expect(window.afterWidth).toBe(0);
  });

  it('uses the same bounded loaded-set window for a genuine vertical side rail', () => {
    const window = calculateReviewFilmstripVerticalWindow(1000, 216, 500 * 72, 0);
    expect(window.startIndex).toBe(497);
    expect(window.endIndex).toBe(505);
    expect(window.activeIndex).toBe(0);
    expect(window.activeOutsideWindow).toBe(true);
    expect(window.renderedCount).toBe(window.endIndex - window.startIndex + 2);
    expect(window.renderedCount).toBeLessThanOrEqual(REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS);
    expect(window.beforeHeight).toBeGreaterThan(0);
    expect(window.afterHeight).toBeGreaterThan(0);
    expect(window.totalHeight).toBeGreaterThan(window.beforeHeight + window.afterHeight);
  });
});
