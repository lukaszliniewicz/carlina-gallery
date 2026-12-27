import {
  type DerivativeFormat,
  type GalleryDerivative,
  type OrdinaryGalleryRecipe,
  type TimelineItem
} from './gallery';
import type { ThumbnailSize } from './GalleryDisplayControls.svelte';

export type RenditionPurpose = 'catalogue' | 'browsing';

export type RecipeRenditions = {
  recipe: OrdinaryGalleryRecipe;
  derivatives: GalleryDerivative[];
  formats: readonly DerivativeFormat[];
};

export type GalleryCardLayout = 'mosaic' | 'grid';

export type ResponsiveRenditionOptions = {
  sizes: string;
};

export type ResponsiveRecipeRenditions = RecipeRenditions & {
  responsive?: ResponsiveRenditionOptions;
};

export type DisplayRendition = {
  image: GalleryDerivative;
  sources: GalleryDerivative[];
};

export const legacyDerivativeFormats: readonly DerivativeFormat[] = ['jxl', 'avif', 'jpeg'];
export const maxFailedRenditionURLs = 3;

const catalogueRecipes = new Set<OrdinaryGalleryRecipe>(['micro', 'dense', 'catalogue', 'tile']);

export function purposeForRecipe(recipe: OrdinaryGalleryRecipe): RenditionPurpose {
  return catalogueRecipes.has(recipe) ? 'catalogue' : 'browsing';
}

export function formatsForRecipe(
  item: Pick<TimelineItem, 'derivative_negotiation'>,
  recipe: OrdinaryGalleryRecipe
): readonly DerivativeFormat[] {
  const negotiation = item.derivative_negotiation;
  if (!negotiation) return legacyDerivativeFormats;
  return purposeForRecipe(recipe) === 'catalogue'
    ? negotiation.catalogue_formats
    : negotiation.browsing_formats;
}

// v1 is the historic JXL→AVIF→JPEG projection. Keep its compatibility fanout
// (including when a new server explicitly projects v1); v2/v3 are selective.
export function initialRequestFormats(
  item: Pick<TimelineItem, 'derivative_negotiation'>,
  recipe: OrdinaryGalleryRecipe
): DerivativeFormat[] {
  const formats = formatsForRecipe(item, recipe);
  return item.derivative_negotiation?.policy_version === 2 || item.derivative_negotiation?.policy_version === 3
    ? [formats[0]!]
    : [...formats];
}

export function selectRecipeRenditions(
  item: Pick<TimelineItem, 'derivatives' | 'derivative_negotiation'>,
  recipes: readonly OrdinaryGalleryRecipe[]
): RecipeRenditions {
  for (const recipe of recipes) {
    const formats = formatsForRecipe(item, recipe);
    const derivatives = orderDerivatives(
      item.derivatives.filter((derivative) => derivative.recipe === recipe),
      formats
    );
    if (derivatives.length) return { recipe, derivatives, formats };
  }
  const recipe = recipes[0]!;
  return { recipe, derivatives: [], formats: formatsForRecipe(item, recipe) };
}

const responsiveFamilies: Record<GalleryCardLayout, readonly OrdinaryGalleryRecipe[]> = {
  grid: ['dense', 'tile'],
  mosaic: ['catalogue', 'lightbox']
};

const historicalResponsiveFallbacks: Record<GalleryCardLayout, readonly OrdinaryGalleryRecipe[]> = {
  grid: ['dense', 'catalogue', 'micro'],
  mosaic: ['catalogue', 'dense', 'micro']
};

const v3GeometryFallbacks: Record<GalleryCardLayout, readonly OrdinaryGalleryRecipe[]> = {
  grid: ['dense', 'tile', 'micro', 'catalogue'],
  mosaic: ['catalogue', 'lightbox']
};

/** Position a full-frame Grid fallback over the same focal crop as the native renderer. */
export function cardObjectPosition(
  item: Pick<TimelineItem, 'width' | 'height' | 'focal_x' | 'focal_y'>,
  layout: GalleryCardLayout,
  recipe: OrdinaryGalleryRecipe
): string {
  if (layout !== 'grid' || recipe !== 'catalogue') {
    return `${item.focal_x * 100}% ${item.focal_y * 100}%`;
  }
  if (![item.width, item.height, item.focal_x, item.focal_y].every(Number.isFinite) ||
      item.width <= 0 || item.height <= 0) return '50% 50%';

  const edge = Math.min(item.width, item.height);
  const position = (length: number, focal: number): number => {
    const overflow = length - edge;
    if (!overflow) return 50;
    // Native cover crops centre the focal point, then clamp to the source edges.
    // CSS percentages instead position the available overflow, not the subject.
    const offset = Math.min(Math.max(Math.round(focal * length - edge / 2), 0), overflow);
    return offset / overflow * 100;
  };
  return `${position(item.width, item.focal_x)}% ${position(item.height, item.focal_y)}%`;
}

/**
 * Selects responsive candidates only from one geometry family. A standalone
 * catalogue fallback can be cropped by the Grid, without joining its srcset.
 * The API's v3 negotiation marker is the boundary for responsive fanout; historical and
 * legacy projections retain the existing single-recipe selection path.
 */
export function selectResponsiveCardRenditions(
  item: Pick<TimelineItem, 'derivatives' | 'derivative_negotiation'>,
  layout: GalleryCardLayout,
  thumbnailSize: ThumbnailSize
): ResponsiveRecipeRenditions {
  if (item.derivative_negotiation?.policy_version !== 3) {
    return selectRecipeRenditions(item, historicalResponsiveFallbacks[layout]);
  }

  const family = responsiveFamilies[layout];
  const familyCandidates = family.flatMap((recipe) =>
    item.derivatives.filter((derivative) => derivative.recipe === recipe && isPositiveIntrinsicWidth(derivative.width))
  );
  if (!familyCandidates.length) return selectRecipeRenditions(item, v3GeometryFallbacks[layout]);

  const preferredFormats = family.flatMap((recipe) => formatsForRecipe(item, recipe));
  const formatOrder = uniqueFormats([
    ...preferredFormats,
    ...familyCandidates.map((derivative) => derivative.format)
  ]);
  const derivatives = orderResponsiveCandidates(familyCandidates, formatOrder);
  return {
    recipe: family[0]!,
    derivatives,
    formats: formatOrder,
    responsive: { sizes: responsiveImageSizes(layout, thumbnailSize) }
  };
}

function orderResponsiveCandidates(
  candidates: readonly GalleryDerivative[],
  formats: readonly DerivativeFormat[]
): GalleryDerivative[] {
  const seenWidths = new Set<string>();
  const ordered: GalleryDerivative[] = [];
  for (const format of formats) {
    const formatCandidates = candidates
      .filter((candidate) => candidate.format === format)
      .sort((left, right) => left.width - right.width || left.id.localeCompare(right.id));
    for (const candidate of formatCandidates) {
      const widthKey = `${format}:${candidate.width}`;
      if (seenWidths.has(widthKey)) continue;
      seenWidths.add(widthKey);
      ordered.push(candidate);
    }
  }
  return ordered;
}

function uniqueFormats(formats: readonly DerivativeFormat[]): DerivativeFormat[] {
  return [...new Set(formats)];
}

function isPositiveIntrinsicWidth(width: number): boolean {
  return Number.isFinite(width) && width > 0;
}

export function responsiveImageSizes(layout: GalleryCardLayout, thumbnailSize: ThumbnailSize): string {
  const columns =
    layout === 'grid'
      ? { compact: [3, 4, 5, 6], comfortable: [3, 3, 4, 5], spacious: [2, 2, 3, 4] }
      : { compact: [3, 3, 4, 5], comfortable: [2, 2, 3, 4], spacious: [2, 2, 3, 3] };
  const [narrow, medium, wide, desktop] = columns[thumbnailSize];
  const columnWidth = (count: number) => `${(100 / count).toFixed(2).replace(/\.00$/, '')}vw`;
  return `auto, (max-width: 620px) ${columnWidth(narrow)}, (max-width: 850px) ${columnWidth(medium)}, (max-width: 1180px) ${columnWidth(wide)}, ${columnWidth(desktop)}`;
}

export function orderDerivatives(
  derivatives: readonly GalleryDerivative[],
  formats: readonly DerivativeFormat[],
  excludedFormats: ReadonlySet<DerivativeFormat> = new Set()
): GalleryDerivative[] {
  return formats.flatMap((format) => {
    if (excludedFormats.has(format)) return [];
    return derivatives.filter((derivative) => derivative.format === format);
  });
}

export function selectDisplayRendition(
  derivatives: readonly GalleryDerivative[],
  formats: readonly DerivativeFormat[],
  excludedFormats: ReadonlySet<DerivativeFormat> = new Set()
): DisplayRendition | null {
  const ordered = orderDerivatives(derivatives, formats, excludedFormats);
  if (!ordered.length) return null;
  const jpeg = ordered.find((derivative) => derivative.format === 'jpeg');
  return {
    // JPEG remains the <img> fallback whenever it is ready. If it is not ready,
    // the first efficient rendition is still a usable image rather than a blank card.
    image: jpeg ?? ordered[0]!,
    sources: ordered.filter((derivative) => derivative.format !== 'jpeg')
  };
}

export function formatLabel(
  derivatives: readonly GalleryDerivative[],
  formats: readonly DerivativeFormat[]
): string {
  return [...new Set(orderDerivatives(derivatives, formats).map((derivative) => derivative.format))]
    .map((format) => (format === 'jpeg' ? 'JPEG' : format.toUpperCase()))
    .join(' · ');
}

export function nextFallbackFormat(
  formats: readonly DerivativeFormat[],
  failedFormat: DerivativeFormat
): DerivativeFormat | null {
  const failedIndex = formats.indexOf(failedFormat);
  return failedIndex >= 0 ? formats[failedIndex + 1] ?? null : null;
}

export function addFailedRenditionURL(
  failedURLs: ReadonlySet<string>,
  url: string
): Set<string> | null {
  if (failedURLs.has(url) || failedURLs.size >= maxFailedRenditionURLs) return null;
  return new Set([...failedURLs, url]);
}
