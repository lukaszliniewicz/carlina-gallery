<script lang="ts">
  import { derivativeURL, type DerivativeFormat, type GalleryDerivative } from './gallery';
  import {
    selectDisplayRendition,
    type ResponsiveRenditionOptions
  } from './derivative-renditions';

  type ImageError = { derivative: GalleryDerivative; url: string };

  let {
    derivatives,
    formats,
    alt,
    loading,
    decoding = 'async',
    draggable = false,
    objectFit,
    objectPosition,
    excludedFormats = new Set<DerivativeFormat>(),
    objectURLOverrides = new Map<string, string>(),
    responsive,
    onimageerror = () => {}
  }: {
    derivatives: GalleryDerivative[];
    formats: readonly DerivativeFormat[];
    alt: string;
    loading?: 'eager' | 'lazy';
    decoding?: 'async' | 'auto' | 'sync';
    draggable?: boolean;
    objectFit?: 'cover' | 'contain';
    objectPosition?: string;
    excludedFormats?: ReadonlySet<DerivativeFormat>;
    objectURLOverrides?: ReadonlyMap<string, string>;
    responsive?: ResponsiveRenditionOptions;
    onimageerror?: (error: ImageError) => void;
  } = $props();

  const exactResponsiveOverride = $derived(
    responsive ? derivatives.find((derivative) => objectURLOverrides.has(derivative.id)) ?? null : null
  );
  const responsiveCandidates = $derived(
    responsive && !exactResponsiveOverride ? responsiveCandidatesFor(derivatives) : []
  );
  const responsiveSourceGroups = $derived(
    groupResponsiveCandidates(responsiveCandidates.filter((candidate) => candidate.format !== 'jpeg'))
  );
  const responsiveJPEGs = $derived(
    responsiveCandidates.filter((candidate) => candidate.format === 'jpeg')
  );
  const responsiveActive = $derived(Boolean(responsive && responsiveCandidates.length));
  const rendition = $derived(
    selectDisplayRendition(
      exactResponsiveOverride ? [exactResponsiveOverride] : derivatives,
      formats,
      excludedFormats
    )
  );

  function handleImageError(event: Event) {
    if (!rendition) return;
    const image = event.currentTarget as HTMLImageElement;
    const url = image.currentSrc || image.src;
    const derivative = responsiveActive
      ? responsiveCandidates.find((candidate) => sameURL(renditionURL(candidate), url, image.baseURI)) ?? rendition.image
      : rendition.sources.find((candidate) => sameURL(renditionURL(candidate), url, image.baseURI))
        ?? (sameURL(renditionURL(rendition.image), url, image.baseURI) ? rendition.image : undefined)
        ?? rendition.image;
    onimageerror({ derivative, url });
  }

  function renditionURL(derivative: GalleryDerivative) {
    return objectURLOverrides.get(derivative.id) ?? derivativeURL(derivative.id);
  }

  function sameURL(candidate: string, actual: string, base: string) {
    try {
      return new URL(candidate, base).href === actual;
    } catch {
      return candidate === actual;
    }
  }

  function responsiveCandidatesFor(candidates: readonly GalleryDerivative[]): GalleryDerivative[] {
    // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Function-local working collection; publish the computed result rather than reactive intermediate mutations.
    const seen = new Set<string>();
    return candidates
      .filter((candidate) => Number.isFinite(candidate.width) && candidate.width > 0)
      .filter((candidate) => {
        const key = `${candidate.format}:${candidate.width}`;
        if (seen.has(key)) return false;
        seen.add(key);
        return true;
      });
  }

  function groupResponsiveCandidates(candidates: readonly GalleryDerivative[]) {
    // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Function-local working collection; publish the computed result rather than reactive intermediate mutations.
    const groups = new Map<GalleryDerivative['media_type'], GalleryDerivative[]>();
    for (const candidate of candidates) {
      const group = groups.get(candidate.media_type) ?? [];
      group.push(candidate);
      groups.set(candidate.media_type, group);
    }
    return [...groups.entries()].map(([mediaType, group]) => ({ mediaType, candidates: group }));
  }

  function responsiveSrcset(candidates: readonly GalleryDerivative[]) {
    return candidates.map((candidate) => `${renditionURL(candidate)} ${candidate.width}w`).join(', ');
  }
</script>

{#if rendition}
  <picture>
    {#if responsiveActive}
      {#each responsiveSourceGroups as group (group.mediaType)}
        <source srcset={responsiveSrcset(group.candidates)} sizes={responsive?.sizes} type={group.mediaType} />
      {/each}
    {:else}
      {#each rendition.sources as source (source.id)}
        <source srcset={renditionURL(source)} type={source.media_type} />
      {/each}
    {/if}
    <img
      src={renditionURL(rendition.image)}
      srcset={responsiveActive && responsiveJPEGs.length ? responsiveSrcset(responsiveJPEGs) : undefined}
      sizes={responsiveActive ? responsive?.sizes : undefined}
      {alt}
      {loading}
      {decoding}
      {draggable}
      style:object-fit={objectFit}
      style:object-position={objectPosition}
      onerror={handleImageError}
    />
  </picture>
{/if}
