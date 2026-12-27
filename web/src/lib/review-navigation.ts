export type ReviewNavigation = 'previous' | 'next' | 'first' | 'last';

export function moveReviewIndex(currentIndex: number, length: number, navigation: ReviewNavigation): number {
  if (!Number.isInteger(length) || length <= 0) return -1;

  const lastIndex = length - 1;
  const index = Math.min(Math.max(Number.isInteger(currentIndex) ? currentIndex : 0, 0), lastIndex);

  switch (navigation) {
    case 'previous':
      return Math.max(0, index - 1);
    case 'next':
      return Math.min(lastIndex, index + 1);
    case 'first':
      return 0;
    case 'last':
      return lastIndex;
  }
}

export function reviewPositionLabel(index: number, length: number): string {
  if (!Number.isInteger(length) || length <= 0) return 'No photographs';
  const safeIndex = Math.min(Math.max(Number.isInteger(index) ? index : 0, 0), length - 1);
  return `Photo ${safeIndex + 1} of ${length}`;
}

type ClosestCapableTarget = EventTarget & {
  closest?: (selectors: string) => Element | null;
};

export function isReviewShortcutEditableTarget(target: EventTarget | null): boolean {
  const candidate = target as ClosestCapableTarget | null;
  return Boolean(
    candidate?.closest?.('input, textarea, select, [contenteditable]:not([contenteditable="false"])')
  );
}
