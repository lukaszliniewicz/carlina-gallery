import { describe, expect, it } from 'vitest';

import {
  REVIEW_TOUCH_SWIPE_THRESHOLD,
  idleReviewTouchState,
  isReviewTouchDeepZoomTarget,
  isReviewTouchInteractiveTarget,
  transitionReviewTouch,
  type ReviewTouchAction,
  type ReviewTouchState
} from './review-touch-navigation';

type BeginAction = Extract<ReviewTouchAction, { kind: 'begin' }>;

function begin(overrides: Partial<BeginAction> = {}) {
  return {
    kind: 'begin' as const,
    pointerId: 7,
    pointerType: 'touch',
    isPrimary: true,
    assetID: 'asset-1',
    revisionID: 'revision-1',
    x: 100,
    y: 100,
    interactive: false,
    inDeepZoom: false,
    ...overrides
  };
}

function tracked(overrides: Partial<BeginAction> = {}): ReviewTouchState {
  return transitionReviewTouch(idleReviewTouchState(), begin(overrides)).state;
}

describe('Review touch navigation', () => {
  it('accepts exactly the 48 CSS-pixel horizontal threshold and maps left to next/right to previous', () => {
    const state = tracked();
    expect(transitionReviewTouch(state, {
      kind: 'end', pointerId: 7, assetID: 'asset-1', revisionID: 'revision-1', x: 100 - REVIEW_TOUCH_SWIPE_THRESHOLD, y: 100, inDeepZoom: false
    }).navigation).toBe('next');
    expect(transitionReviewTouch(state, {
      kind: 'end', pointerId: 7, assetID: 'asset-1', revisionID: 'revision-1', x: 100 + REVIEW_TOUCH_SWIPE_THRESHOLD, y: 100, inDeepZoom: false
    }).navigation).toBe('previous');
  });

  it('rejects short, vertical, and equal-axis movement', () => {
    const cases = [
      { x: 100 - REVIEW_TOUCH_SWIPE_THRESHOLD + 1, y: 100 },
      { x: 100 - 70, y: 100 - 70 },
      { x: 100 - 40, y: 100 - 60 }
    ];
    for (const point of cases) {
      const result = transitionReviewTouch(tracked(), {
        kind: 'end', pointerId: 7, assetID: 'asset-1', revisionID: 'revision-1', x: point.x, y: point.y, inDeepZoom: false
      });
      expect(result.navigation).toBeNull();
      expect(result.state).toEqual(idleReviewTouchState());
    }
  });

  it('cancels on pointer identity, second touch, pinch, and explicit cancellation', () => {
    expect(transitionReviewTouch(tracked(), { kind: 'move', pointerId: 8, x: 30, y: 30 }).state).toEqual(idleReviewTouchState());
    expect(transitionReviewTouch(tracked(), begin({ pointerId: 8, isPrimary: false })).state).toEqual(idleReviewTouchState());
    expect(transitionReviewTouch(tracked(), begin({ pointerType: 'pen' })).state).toEqual(idleReviewTouchState());
    expect(transitionReviewTouch(tracked(), { kind: 'cancel' }).state).toEqual(idleReviewTouchState());
  });

  it('fences the gesture to the exact asset and revision and deep-zoom mode', () => {
    const state = tracked();
    for (const end of [
      { assetID: 'asset-2', revisionID: 'revision-1', inDeepZoom: false },
      { assetID: 'asset-1', revisionID: 'revision-2', inDeepZoom: false },
      { assetID: 'asset-1', revisionID: 'revision-1', inDeepZoom: true }
    ]) {
      const result = transitionReviewTouch(state, {
        kind: 'end', pointerId: 7, ...end, x: 20, y: 100
      });
      expect(result.navigation).toBeNull();
      expect(result.state).toEqual(idleReviewTouchState());
    }
  });

  it('cancels when the selected item changes while the pointer is down', () => {
    const result = transitionReviewTouch(tracked(), {
      kind: 'selection-change', assetID: 'asset-2', revisionID: 'revision-1'
    });
    expect(result.state).toEqual(idleReviewTouchState());
  });

  it('rejects interactive and deep-zoom origins without consulting global DOM state', () => {
    const requestedSelectors: string[] = [];
    const target = {
      closest: (selectors: string) => {
        requestedSelectors.push(selectors);
        return {} as Element;
      }
    } as unknown as EventTarget;
    expect(isReviewTouchInteractiveTarget(target)).toBe(true);
    expect(isReviewTouchDeepZoomTarget(target)).toBe(true);
    expect(requestedSelectors[0]).toContain('button');
    expect(requestedSelectors[1]).toContain('.deep-zoom-stage');
    expect(isReviewTouchInteractiveTarget(null)).toBe(false);
    expect(isReviewTouchDeepZoomTarget(null)).toBe(false);
  });
});
