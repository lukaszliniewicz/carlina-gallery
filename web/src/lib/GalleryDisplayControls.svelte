<script lang="ts" module>
  export type { GalleryLayout, ThumbnailSize } from './photo-surface-preferences';
</script>

<script lang="ts">
  import type { GalleryLayout, ThumbnailSize } from './photo-surface-preferences';

  let {
    layout,
    showDetails,
    thumbnailSize,
    onlayoutchange,
    ondetailschange,
    onthumbnailsizechange
  }: {
    layout: GalleryLayout;
    showDetails: boolean;
    thumbnailSize: ThumbnailSize;
    onlayoutchange: (layout: GalleryLayout) => void;
    ondetailschange: (showDetails: boolean) => void;
    onthumbnailsizechange: (thumbnailSize: ThumbnailSize) => void;
  } = $props();
</script>

<div class="view-controls gallery-display-controls" role="group" aria-label="Gallery display controls">
  <button
    class:active={layout === 'mosaic'}
    type="button"
    aria-label="Mosaic gallery layout"
    aria-pressed={layout === 'mosaic'}
    title="Mosaic layout"
    onclick={() => onlayoutchange('mosaic')}
  >
    <svg viewBox="0 0 24 24" aria-hidden="true">
      <rect x="3" y="3" width="8" height="6"></rect>
      <rect x="14" y="3" width="7" height="10"></rect>
      <rect x="3" y="12" width="8" height="9"></rect>
      <rect x="14" y="16" width="7" height="5"></rect>
    </svg>
  </button>
  <button
    class:active={layout === 'grid'}
    type="button"
    aria-label="Grid gallery layout"
    aria-pressed={layout === 'grid'}
    title="Grid layout"
    onclick={() => onlayoutchange('grid')}
  >
    <svg viewBox="0 0 24 24" aria-hidden="true">
      <rect x="3" y="3" width="7" height="7"></rect>
      <rect x="14" y="3" width="7" height="7"></rect>
      <rect x="3" y="14" width="7" height="7"></rect>
      <rect x="14" y="14" width="7" height="7"></rect>
    </svg>
  </button>
  <span class="gallery-display-divider" aria-hidden="true"></span>
  <button
    class:active={thumbnailSize === 'compact'}
    type="button"
    aria-label="Compact thumbnail size"
    aria-pressed={thumbnailSize === 'compact'}
    title="Compact thumbnails"
    onclick={() => onthumbnailsizechange('compact')}
  >
    <svg viewBox="0 0 24 24" aria-hidden="true">
      <rect x="3" y="3" width="4" height="4"></rect>
      <rect x="10" y="3" width="4" height="4"></rect>
      <rect x="17" y="3" width="4" height="4"></rect>
      <rect x="3" y="10" width="4" height="4"></rect>
      <rect x="10" y="10" width="4" height="4"></rect>
      <rect x="17" y="10" width="4" height="4"></rect>
      <rect x="3" y="17" width="4" height="4"></rect>
      <rect x="10" y="17" width="4" height="4"></rect>
      <rect x="17" y="17" width="4" height="4"></rect>
    </svg>
  </button>
  <button
    class:active={thumbnailSize === 'comfortable'}
    type="button"
    aria-label="Comfortable thumbnail size"
    aria-pressed={thumbnailSize === 'comfortable'}
    title="Comfortable thumbnails"
    onclick={() => onthumbnailsizechange('comfortable')}
  >
    <svg viewBox="0 0 24 24" aria-hidden="true">
      <rect x="3" y="3" width="7" height="7"></rect>
      <rect x="14" y="3" width="7" height="7"></rect>
      <rect x="3" y="14" width="7" height="7"></rect>
      <rect x="14" y="14" width="7" height="7"></rect>
    </svg>
  </button>
  <button
    class:active={thumbnailSize === 'spacious'}
    type="button"
    aria-label="Spacious thumbnail size"
    aria-pressed={thumbnailSize === 'spacious'}
    title="Spacious thumbnails"
    onclick={() => onthumbnailsizechange('spacious')}
  >
    <svg viewBox="0 0 24 24" aria-hidden="true">
      <rect x="3" y="3" width="8" height="8"></rect>
      <rect x="13" y="13" width="8" height="8"></rect>
    </svg>
  </button>
  <button
    class:active={showDetails}
    class="details-toggle"
    type="button"
    aria-label={showDetails ? 'Hide photograph details' : 'Show photograph details'}
    aria-pressed={showDetails}
    title={showDetails ? 'Hide details' : 'Show details'}
    onclick={() => ondetailschange(!showDetails)}
  >
    <svg viewBox="0 0 24 24" aria-hidden="true">
      <path d="M3 12s3.2-5 9-5 9 5 9 5-3.2 5-9 5-9-5-9-5Z"></path>
      <circle cx="12" cy="12" r="2.3"></circle>
    </svg>
  </button>
</div>
