import { describe, expect, it } from 'vitest';

import type { GalleryDerivative, TimelineItem } from './gallery';
import {
  addFailedRenditionURL,
  cardObjectPosition,
  formatLabel,
  formatsForRecipe,
  initialRequestFormats,
  nextFallbackFormat,
  responsiveImageSizes,
  selectDisplayRendition,
  selectRecipeRenditions,
  selectResponsiveCardRenditions
} from './derivative-renditions';

const derivatives: GalleryDerivative[] = [
  {
    id: 'catalogue-jxl',
    recipe: 'catalogue',
    format: 'jxl',
    media_type: 'image/jxl',
    width: 768,
    height: 512,
    bytes: 10
  },
  {
    id: 'catalogue-jpeg',
    recipe: 'catalogue',
    format: 'jpeg',
    media_type: 'image/jpeg',
    width: 768,
    height: 512,
    bytes: 20
  },
  {
    id: 'screen-avif',
    recipe: 'screen',
    format: 'avif',
    media_type: 'image/avif',
    width: 1440,
    height: 960,
    bytes: 30
  }
];

const negotiated: Pick<TimelineItem, 'derivatives' | 'derivative_negotiation'> = {
  derivatives,
  derivative_negotiation: {
    policy_version: 3,
    catalogue_formats: ['jpeg', 'jxl'],
    browsing_formats: ['avif', 'jpeg']
  }
};

describe('derivative rendition negotiation', () => {
  it('uses the recipe-specific advertised order and asks new servers for one initial format', () => {
    expect(formatsForRecipe(negotiated, 'catalogue')).toEqual(['jpeg', 'jxl']);
    expect(formatsForRecipe(negotiated, 'tile')).toEqual(['jpeg', 'jxl']);
    expect(formatsForRecipe(negotiated, 'screen')).toEqual(['avif', 'jpeg']);
    expect(initialRequestFormats(negotiated, 'screen')).toEqual(['avif']);
    expect(selectRecipeRenditions(negotiated, ['screen', 'catalogue'])).toMatchObject({
      recipe: 'screen',
      formats: ['avif', 'jpeg'],
      derivatives: [{ id: 'screen-avif' }]
    });
  });

  it('keeps the complete historic request for legacy and v1 policy projections', () => {
    const legacy: Pick<TimelineItem, 'derivatives' | 'derivative_negotiation'> = { derivatives };
    expect(formatsForRecipe(legacy, 'lightbox')).toEqual(['jxl', 'avif', 'jpeg']);
    expect(initialRequestFormats(legacy, 'lightbox')).toEqual(['jxl', 'avif', 'jpeg']);
    const v1 = {
      derivatives,
      derivative_negotiation: {
        policy_version: 1 as const,
        catalogue_formats: ['jxl', 'avif', 'jpeg'],
        browsing_formats: ['jxl', 'avif', 'jpeg']
      }
    } satisfies Pick<TimelineItem, 'derivatives' | 'derivative_negotiation'>;
    expect(initialRequestFormats(v1, 'lightbox')).toEqual(['jxl', 'avif', 'jpeg']);
  });

  it('displays a policy-ordered efficient rendition without a JPEG while retaining JPEG as an img fallback when ready', () => {
    const efficientOnly = selectDisplayRendition([derivatives[2]!], ['avif', 'jpeg']);
    expect(efficientOnly).toMatchObject({ image: { id: 'screen-avif' }, sources: [{ id: 'screen-avif' }] });

    const withJPEG = selectDisplayRendition(derivatives.slice(0, 2), ['jxl', 'jpeg']);
    expect(withJPEG).toMatchObject({
      image: { id: 'catalogue-jpeg' },
      sources: [{ id: 'catalogue-jxl' }]
    });
    expect(formatLabel(derivatives.slice(0, 2), ['jxl', 'jpeg'])).toBe('JXL · JPEG');
  });

  it('advances through only the next declared fallback', () => {
    expect(nextFallbackFormat(['jxl', 'avif', 'jpeg'], 'jxl')).toBe('avif');
    expect(nextFallbackFormat(['jxl', 'avif', 'jpeg'], 'avif')).toBe('jpeg');
    expect(nextFallbackFormat(['jxl', 'avif', 'jpeg'], 'jpeg')).toBeNull();
  });

  it('bounds failed rendition URL state so a broken image cannot loop forever', () => {
    const first = addFailedRenditionURL(new Set(), 'https://gallery.test/jxl');
    const second = addFailedRenditionURL(first!, 'https://gallery.test/avif');
    const third = addFailedRenditionURL(second!, 'https://gallery.test/jpeg');
    expect(addFailedRenditionURL(third!, 'https://gallery.test/other')).toBeNull();
    expect(addFailedRenditionURL(third!, 'https://gallery.test/jpeg')).toBeNull();
  });

  it('keeps responsive Grid candidates inside the cover geometry family and orders unique widths', () => {
    const item = {
      derivatives: [
        { ...derivatives[0]!, id: 'dense-jxl-320', recipe: 'dense', width: 320 },
        { ...derivatives[0]!, id: 'dense-jxl-invalid', recipe: 'dense', width: 0 },
        { ...derivatives[0]!, id: 'tile-jxl-320-duplicate', recipe: 'tile', width: 320 },
        { ...derivatives[0]!, id: 'tile-jxl-768', recipe: 'tile', width: 768 },
        { ...derivatives[1]!, id: 'tile-jpeg-768', recipe: 'tile', width: 768 },
        { ...derivatives[2]!, id: 'tile-avif-768', recipe: 'tile', width: 768 },
        { ...derivatives[2]!, id: 'screen-avif-2560', recipe: 'screen', width: 2560 }
      ],
      derivative_negotiation: {
        policy_version: 3 as const,
        catalogue_formats: ['jxl', 'avif', 'jpeg'] as const,
        browsing_formats: ['avif', 'jpeg'] as const
      }
    } satisfies Pick<TimelineItem, 'derivatives' | 'derivative_negotiation'>;

    const selected = selectResponsiveCardRenditions(item, 'grid', 'comfortable');
    expect(selected.responsive?.sizes).toContain('auto,');
    expect(selected.derivatives.map((derivative) => derivative.id)).toEqual([
      'dense-jxl-320',
      'tile-jxl-768',
      'tile-avif-768',
      'tile-jpeg-768'
    ]);
    expect(formatLabel(selected.derivatives, selected.formats)).toBe('JXL · AVIF · JPEG');
    expect(selected.derivatives.every((derivative) => ['dense', 'tile'].includes(derivative.recipe))).toBe(true);
    expect(selected.derivatives.some((derivative) => derivative.recipe === 'catalogue')).toBe(false);
    expect(selected.derivatives.some((derivative) => derivative.recipe === 'screen')).toBe(false);
  });

  it('keeps responsive Mosaic candidates full-frame and never mixes the cover family', () => {
    const item = {
      derivatives: [
        { ...derivatives[0]!, id: 'catalogue-jxl-768', recipe: 'catalogue', width: 768 },
        { ...derivatives[1]!, id: 'catalogue-jpeg-768', recipe: 'catalogue', width: 768 },
        { ...derivatives[2]!, id: 'lightbox-avif-1440', recipe: 'lightbox', width: 1440 },
        { ...derivatives[1]!, id: 'lightbox-jpeg-1440', recipe: 'lightbox', width: 1440 },
        { ...derivatives[0]!, id: 'dense-jxl-320', recipe: 'dense', width: 320 }
      ],
      derivative_negotiation: {
        policy_version: 3 as const,
        catalogue_formats: ['jxl', 'jpeg'] as const,
        browsing_formats: ['avif', 'jpeg'] as const
      }
    } satisfies Pick<TimelineItem, 'derivatives' | 'derivative_negotiation'>;

    const selected = selectResponsiveCardRenditions(item, 'mosaic', 'spacious');
    expect(selected.derivatives.map((derivative) => derivative.id)).toEqual([
      'catalogue-jxl-768',
      'catalogue-jpeg-768',
      'lightbox-jpeg-1440',
      'lightbox-avif-1440'
    ]);
    expect(selected.derivatives.every((derivative) => ['catalogue', 'lightbox'].includes(derivative.recipe))).toBe(true);
    expect(selected.derivatives.some((derivative) => derivative.recipe === 'dense')).toBe(false);
  });

  it('keeps historical and cropped fallback order without mixing v3 geometry families', () => {
    const historical = {
      derivatives: [{ ...derivatives[0]!, recipe: 'dense' }],
      derivative_negotiation: {
        policy_version: 2 as const,
        catalogue_formats: ['jxl', 'avif', 'jpeg'],
        browsing_formats: ['jxl', 'avif', 'jpeg']
      }
    } satisfies Pick<TimelineItem, 'derivatives' | 'derivative_negotiation'>;
    expect(selectResponsiveCardRenditions(historical, 'grid', 'comfortable')).not.toHaveProperty('responsive');

    const noPrimary = {
      derivatives: [
        { ...derivatives[1]!, id: 'catalogue-jpeg-768', recipe: 'catalogue' },
        { ...derivatives[0]!, id: 'micro-jxl-96', recipe: 'micro', width: 96 }
      ],
      derivative_negotiation: {
        policy_version: 3 as const,
        catalogue_formats: ['jxl', 'jpeg'],
        browsing_formats: ['avif', 'jpeg']
      }
    } satisfies Pick<TimelineItem, 'derivatives' | 'derivative_negotiation'>;
    expect(selectResponsiveCardRenditions(noPrimary, 'grid', 'compact')).toMatchObject({
      recipe: 'micro',
      derivatives: [{ id: 'micro-jxl-96' }]
    });
    expect(selectResponsiveCardRenditions({ ...noPrimary, derivatives: [{ ...noPrimary.derivatives[1]!, recipe: 'dense' }] }, 'mosaic', 'compact')).toMatchObject({
      recipe: 'catalogue',
      derivatives: []
    });
  });

  it.each(['jpeg', 'avif', 'jxl'] as const)('uses a lone full-frame %s preview for Grid without a mixed srcset', (format) => {
    const item = {
      derivatives: [{ ...derivatives[1]!, id: `catalogue-${format}`, format, media_type: { jpeg: 'image/jpeg', avif: 'image/avif', jxl: 'image/jxl' }[format] as GalleryDerivative['media_type'] }],
      derivative_negotiation: {
        policy_version: 3 as const,
        catalogue_formats: [format, ...(['jpeg'] as const).filter((entry) => entry !== format)],
        browsing_formats: ['avif', 'jpeg'] as const
      }
    } satisfies Pick<TimelineItem, 'derivatives' | 'derivative_negotiation'>;
    const selected = selectResponsiveCardRenditions(item, 'grid', 'comfortable');
    expect(selected.recipe).toBe('catalogue');
    expect(selected.derivatives.map((entry) => entry.id)).toEqual([`catalogue-${format}`]);
    expect(selected).not.toHaveProperty('responsive');
    expect(selectDisplayRendition(selected.derivatives, selected.formats)?.image.format).toBe(format);
  });

  it.each([
    { width: 1200, height: 800, x: 0.4, y: 0.9, expected: '20% 50%' },
    { width: 800, height: 1200, x: 0.9, y: 0.4, expected: '50% 20%' },
    { width: 2400, height: 600, x: 0.2, y: 0.5, expected: '10% 50%' },
    { width: 1200, height: 800, x: 0.2, y: 0.5, expected: '0% 50%' },
    { width: 1200, height: 800, x: 0.8, y: 0.5, expected: '100% 50%' },
    { width: 800, height: 1200, x: 0.5, y: 0, expected: '50% 0%' },
    { width: 800, height: 1200, x: 0.5, y: 1, expected: '50% 100%' },
    { width: 768, height: 768, x: 0, y: 1, expected: '50% 50%' }
  ])('matches the native focal crop for $width × $height at $x/$y', ({ width, height, x, y, expected }) => {
    expect(cardObjectPosition({ width, height, focal_x: x, focal_y: y }, 'grid', 'catalogue')).toBe(expected);
  });

  it('retains native source-pixel rounding and leaves already-cropped or Mosaic positioning unchanged', () => {
    const item = { width: 101, height: 80, focal_x: 0.5, focal_y: 0.2 };
    expect(cardObjectPosition(item, 'grid', 'catalogue')).toBe(`${11 / 21 * 100}% 50%`);
    expect(cardObjectPosition(item, 'grid', 'dense')).toBe('50% 20%');
    expect(cardObjectPosition(item, 'mosaic', 'catalogue')).toBe('50% 20%');
    expect(cardObjectPosition({ ...item, width: 0 }, 'grid', 'catalogue')).toBe('50% 50%');
  });

  it('provides layout- and size-aware lazy-image fallback sizes', () => {
    expect(responsiveImageSizes('grid', 'compact')).toBe(
      'auto, (max-width: 620px) 33.33vw, (max-width: 850px) 25vw, (max-width: 1180px) 20vw, 16.67vw'
    );
    expect(responsiveImageSizes('mosaic', 'spacious')).toContain('auto,');
    expect(responsiveImageSizes('mosaic', 'spacious')).not.toBe(responsiveImageSizes('grid', 'spacious'));
  });
});
