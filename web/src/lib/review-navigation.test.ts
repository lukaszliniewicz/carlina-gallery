import { describe, expect, it } from 'vitest';

import {
  isReviewShortcutEditableTarget,
  moveReviewIndex,
  reviewPositionLabel
} from './review-navigation';

describe('Review workspace navigation', () => {
  it('keeps the first item bounded without wrapping', () => {
    expect(moveReviewIndex(0, 3, 'previous')).toBe(0);
    expect(moveReviewIndex(0, 3, 'first')).toBe(0);
    expect(moveReviewIndex(0, 3, 'next')).toBe(1);
  });

  it('moves through a middle item in both directions', () => {
    expect(moveReviewIndex(1, 3, 'previous')).toBe(0);
    expect(moveReviewIndex(1, 3, 'next')).toBe(2);
    expect(moveReviewIndex(1, 3, 'first')).toBe(0);
    expect(moveReviewIndex(1, 3, 'last')).toBe(2);
  });

  it('keeps the last item bounded without wrapping', () => {
    expect(moveReviewIndex(2, 3, 'next')).toBe(2);
    expect(moveReviewIndex(2, 3, 'last')).toBe(2);
    expect(moveReviewIndex(2, 3, 'previous')).toBe(1);
  });

  it('has no navigable position for an empty review set', () => {
    expect(moveReviewIndex(0, 0, 'next')).toBe(-1);
    expect(reviewPositionLabel(0, 0)).toBe('No photographs');
  });

  it('labels a bounded current position for assistive technology', () => {
    expect(reviewPositionLabel(-1, 3)).toBe('Photo 1 of 3');
    expect(reviewPositionLabel(1, 3)).toBe('Photo 2 of 3');
    expect(reviewPositionLabel(99, 3)).toBe('Photo 3 of 3');
  });

  it('recognizes editable shortcut targets without needing document-global state', () => {
    let requestedSelectors = '';
    const editableTarget = {
      closest: (selectors: string) => {
        requestedSelectors = selectors;
        return {} as Element;
      }
    } as unknown as EventTarget;

    expect(isReviewShortcutEditableTarget(editableTarget)).toBe(true);
    expect(requestedSelectors).toContain('input');
    expect(requestedSelectors).toContain('textarea');
    expect(requestedSelectors).toContain('select');
    expect(requestedSelectors).toContain('[contenteditable]');
    expect(isReviewShortcutEditableTarget(null)).toBe(false);
  });
});
