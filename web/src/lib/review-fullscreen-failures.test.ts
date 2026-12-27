import { describe, expect, it } from 'vitest';

import type { DerivativeFormat, GalleryDerivative } from './gallery';
import { addFailedRenditionURL } from './derivative-renditions';
import {
  emptyReviewFullscreenFailureState,
  recordReviewFullscreenFailure,
  selectReviewFullscreenFallback
} from './review-fullscreen-failures';

function screen(format: DerivativeFormat): GalleryDerivative {
  return {
    id: `screen-${format}`,
    recipe: 'screen',
    format,
    media_type: format === 'jpeg' ? 'image/jpeg' : `image/${format}`,
    width: 2560,
    height: 1440,
    bytes: 1
  };
}

describe('Review fullscreen screen failures', () => {
  it('keeps three distinct screen failures local so ordinary failures retain their full budget', () => {
    let fullscreen = emptyReviewFullscreenFailureState();
    for (const format of ['jxl', 'avif', 'jpeg'] as const) {
      fullscreen = recordReviewFullscreenFailure(fullscreen, format, `screen-${format}`)!;
    }

    expect(fullscreen.failedURLs).toHaveLength(3);
    expect(fullscreen.failedFormats).toEqual(new Set(['jxl', 'avif', 'jpeg']));
    expect(recordReviewFullscreenFailure(fullscreen, 'jpeg', 'screen-fourth')).toBeNull();

    let ordinaryURLs = new Set<string>();
    for (const url of ['lightbox-jxl', 'lightbox-avif', 'lightbox-jpeg']) {
      ordinaryURLs = addFailedRenditionURL(ordinaryURLs, url)!;
    }
    expect(ordinaryURLs).toHaveLength(3);
  });

  it('never re-adopts a screen format after its decode failure', () => {
    const derivatives = [screen('jxl'), screen('avif'), screen('jpeg')];
    let fullscreen = emptyReviewFullscreenFailureState();

    expect(selectReviewFullscreenFallback(derivatives, fullscreen.failedFormats)?.format).toBe('jxl');
    fullscreen = recordReviewFullscreenFailure(fullscreen, 'jxl', 'screen-jxl')!;
    expect(selectReviewFullscreenFallback(derivatives, fullscreen.failedFormats)?.format).toBe('avif');
    fullscreen = recordReviewFullscreenFailure(fullscreen, 'avif', 'screen-avif')!;
    expect(selectReviewFullscreenFallback(derivatives, fullscreen.failedFormats)?.format).toBe('jpeg');
    fullscreen = recordReviewFullscreenFailure(fullscreen, 'jpeg', 'screen-jpeg')!;
    expect(selectReviewFullscreenFallback(derivatives, fullscreen.failedFormats)).toBeNull();
  });

  it('deduplicates the same screen URL without consuming another local slot', () => {
    const first = recordReviewFullscreenFailure(emptyReviewFullscreenFailureState(), 'avif', 'screen-avif')!;
    expect(recordReviewFullscreenFailure(first, 'avif', 'screen-avif')).toBeNull();
    expect(first.failedURLs).toHaveLength(1);
  });
});
