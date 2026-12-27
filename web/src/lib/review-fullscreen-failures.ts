import { maxFailedRenditionURLs } from './derivative-renditions';
import type { DerivativeFormat, GalleryDerivative } from './gallery';

export type ReviewFullscreenFailureState = {
  failedURLs: ReadonlySet<string>;
  failedFormats: ReadonlySet<DerivativeFormat>;
};

export function emptyReviewFullscreenFailureState(): ReviewFullscreenFailureState {
  return { failedURLs: new Set(), failedFormats: new Set() };
}

export function recordReviewFullscreenFailure(
  state: ReviewFullscreenFailureState,
  format: DerivativeFormat,
  url: string
): ReviewFullscreenFailureState | null {
  if (state.failedURLs.has(url) || state.failedURLs.size >= maxFailedRenditionURLs) return null;
  return {
    failedURLs: new Set([...state.failedURLs, url]),
    failedFormats: new Set([...state.failedFormats, format])
  };
}

export function selectReviewFullscreenFallback(
  derivatives: readonly GalleryDerivative[],
  excludedFormats: ReadonlySet<DerivativeFormat>
): GalleryDerivative | null {
  return derivatives.find(
    (candidate) => candidate.recipe === 'screen' && !excludedFormats.has(candidate.format)
  ) ?? null;
}
