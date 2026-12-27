import type { ReviewNavigation } from './review-navigation';

export const REVIEW_TOUCH_SWIPE_THRESHOLD = 48;

export type ReviewTouchState =
  | { kind: 'idle' }
  | {
      kind: 'tracking';
      pointerId: number;
      assetID: string;
      revisionID: string;
      startX: number;
      startY: number;
    };

export type ReviewTouchAction =
  | {
      kind: 'begin';
      pointerId: number;
      pointerType: string;
      isPrimary: boolean;
      assetID: string;
      revisionID: string;
      x: number;
      y: number;
      interactive: boolean;
      inDeepZoom: boolean;
    }
  | { kind: 'move'; pointerId: number; x: number; y: number }
  | {
      kind: 'end';
      pointerId: number;
      assetID: string;
      revisionID: string;
      x: number;
      y: number;
      inDeepZoom: boolean;
    }
  | { kind: 'cancel' }
  | { kind: 'selection-change'; assetID: string; revisionID: string };

export interface ReviewTouchTransition {
  state: ReviewTouchState;
  navigation: ReviewNavigation | null;
}

export function idleReviewTouchState(): ReviewTouchState {
  return { kind: 'idle' };
}

export function transitionReviewTouch(
  state: ReviewTouchState,
  action: ReviewTouchAction
): ReviewTouchTransition {
  if (action.kind === 'begin') {
    // A second touch, a non-primary pointer, or an interactive/deep-zoom
    // origin cancels the one-finger ordinary-preview gesture completely.
    if (
      state.kind === 'tracking' ||
      action.pointerType !== 'touch' ||
      !action.isPrimary ||
      action.interactive ||
      action.inDeepZoom
    ) {
      return { state: idleReviewTouchState(), navigation: null };
    }
    return {
      state: {
        kind: 'tracking',
        pointerId: action.pointerId,
        assetID: action.assetID,
        revisionID: action.revisionID,
        startX: action.x,
        startY: action.y
      },
      navigation: null
    };
  }

  if (action.kind === 'cancel') {
    return { state: idleReviewTouchState(), navigation: null };
  }

  if (state.kind !== 'tracking') {
    return { state: idleReviewTouchState(), navigation: null };
  }

  if (action.kind === 'selection-change') {
    return state.assetID === action.assetID && state.revisionID === action.revisionID
      ? { state, navigation: null }
      : { state: idleReviewTouchState(), navigation: null };
  }

  if (action.pointerId !== state.pointerId) {
    return { state: idleReviewTouchState(), navigation: null };
  }

  if (action.kind === 'move') {
    return { state, navigation: null };
  }

  if (
    action.inDeepZoom ||
    action.assetID !== state.assetID ||
    action.revisionID !== state.revisionID
  ) {
    return { state: idleReviewTouchState(), navigation: null };
  }

  const deltaX = action.x - state.startX;
  const deltaY = action.y - state.startY;
  const horizontalDistance = Math.abs(deltaX);
  const verticalDistance = Math.abs(deltaY);
  if (
    horizontalDistance < REVIEW_TOUCH_SWIPE_THRESHOLD ||
    horizontalDistance <= verticalDistance
  ) {
    return { state: idleReviewTouchState(), navigation: null };
  }

  return {
    state: idleReviewTouchState(),
    navigation: deltaX < 0 ? 'next' : 'previous'
  };
}

type ClosestCapableTarget = EventTarget & {
  closest?: (selectors: string) => Element | null;
};

export function isReviewTouchInteractiveTarget(target: EventTarget | null): boolean {
  const candidate = target as ClosestCapableTarget | null;
  return Boolean(
    candidate?.closest?.(
      'a, button, input, textarea, select, summary, [contenteditable]:not([contenteditable="false"]), [role="button"], [role="link"]'
    )
  );
}

export function isReviewTouchDeepZoomTarget(target: EventTarget | null): boolean {
  const candidate = target as ClosestCapableTarget | null;
  return Boolean(candidate?.closest?.('.deep-zoom-stage'));
}
