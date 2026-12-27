<script lang="ts">
  import { onMount, tick } from 'svelte';

  import DerivativeRendition from './DerivativeRendition.svelte';
  import { selectRecipeRenditions } from './derivative-renditions';
  import {
    calculateReviewFilmstripWindow,
    normalizeReviewFilmstripIndex,
    REVIEW_FILMSTRIP_GAP,
    REVIEW_FILMSTRIP_ITEM_WIDTH,
    REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS,
    type ReviewFilmstripWindow
  } from './review-filmstrip';
  import type { PlacesFilmstripItem } from './places-filmstrip';

  let {
    kind,
    items,
    count,
    truncated = false,
    selectedFeatureID = '',
    onselect = () => {},
    onreview = () => {}
  }: {
    kind: 'points' | 'cluster';
    items: PlacesFilmstripItem[];
    count: number;
    truncated?: boolean;
    selectedFeatureID?: string;
    onselect?: (item: PlacesFilmstripItem) => void;
    onreview?: (item: PlacesFilmstripItem, opener: HTMLElement) => void;
  } = $props();

  let viewport = $state<HTMLElement>();
  let viewportWidth = $state(0);
  let scrollLeft = $state(0);
  let animationFrame: number | null = null;
  let revealGeneration = 0;
  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Non-reactive request/timer/DOM bookkeeping; visible state is published separately.
  const buttonElements = new Map<number, HTMLButtonElement>();

  const activeIndex = $derived(normalizeReviewFilmstripIndex(
    items.findIndex((entry) => entry.feature_id === selectedFeatureID),
    items.length
  ));
  const selectedEntry = $derived(
    activeIndex >= 0 && activeIndex < items.length && items[activeIndex]?.feature_id === selectedFeatureID
      ? items[activeIndex]
      : undefined
  );
  const filmstripWindow = $derived<ReviewFilmstripWindow>(calculateReviewFilmstripWindow(
    items.length,
    viewportWidth,
    scrollLeft,
    activeIndex,
    { maxRenderedItems: REVIEW_FILMSTRIP_MAX_RENDERED_ITEMS }
  ));
  const renderedIndices = $derived.by(() => {
    if (filmstripWindow.endIndex < filmstripWindow.startIndex) return [];
    const indices = Array.from(
      { length: filmstripWindow.endIndex - filmstripWindow.startIndex + 1 },
      (_, offset) => filmstripWindow.startIndex + offset
    );
    if (filmstripWindow.activeOutsideWindow && filmstripWindow.activeIndex >= 0) {
      indices.push(filmstripWindow.activeIndex);
    }
    return indices;
  });
  const summary = $derived(
    truncated || count > items.length
      ? `Showing ${items.length} of ${count} map photographs; the filmstrip is bounded.`
      : `${items.length} map ${items.length === 1 ? 'photograph' : 'photographs'} loaded.`
  );

  function updateWindow() {
    if (!viewport) return;
    viewportWidth = viewport.clientWidth;
    scrollLeft = viewport.scrollLeft;
  }

  function scheduleWindowUpdate() {
    if (animationFrame !== null || typeof requestAnimationFrame !== 'function') return;
    animationFrame = requestAnimationFrame(() => {
      animationFrame = null;
      updateWindow();
    });
  }

  function registerButton(node: HTMLButtonElement, index: number) {
    buttonElements.set(index, node);
    return {
      update(nextIndex: number) {
        if (nextIndex === index) return;
        buttonElements.delete(index);
        index = nextIndex;
        buttonElements.set(index, node);
      },
      destroy() {
        if (buttonElements.get(index) === node) buttonElements.delete(index);
      }
    };
  }

  async function revealSelected(index: number) {
    const generation = ++revealGeneration;
    await tick();
    if (generation !== revealGeneration || !viewport || index < 0) return;
    const button = buttonElements.get(index);
    if (!button) return;
    const item = button.closest<HTMLElement>('.places-filmstrip-item');
    if (!item) return;
    const start = item.offsetLeft;
    const extent = item.offsetWidth;
    const visibleStart = viewport.scrollLeft;
    const visibleEnd = visibleStart + viewport.clientWidth;
    if (start >= visibleStart && start + extent <= visibleEnd) return;
    const centered = start - Math.max(0, (viewport.clientWidth - extent) / 2);
    viewport.scrollTo({
      left: Math.min(Math.max(0, viewport.scrollWidth - viewport.clientWidth), Math.max(0, centered)),
      behavior: prefersReducedMotion() ? 'auto' : 'smooth'
    });
  }

  function prefersReducedMotion(): boolean {
    return typeof window !== 'undefined' && typeof window.matchMedia === 'function' &&
      window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  }

  $effect(() => {
    void items.length;
    void activeIndex;
    if (viewport) updateWindow();
    void revealSelected(activeIndex);
  });

  onMount(() => {
    if (!viewport) return;
    const onViewportChange = () => scheduleWindowUpdate();
    viewport.addEventListener('scroll', onViewportChange, { passive: true });
    window.addEventListener('resize', onViewportChange);
    const observer = typeof ResizeObserver === 'function' ? new ResizeObserver(onViewportChange) : null;
    observer?.observe(viewport);
    updateWindow();

    return () => {
      viewport?.removeEventListener('scroll', onViewportChange);
      window.removeEventListener('resize', onViewportChange);
      observer?.disconnect();
      if (animationFrame !== null && typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(animationFrame);
        animationFrame = null;
      }
      revealGeneration += 1;
      buttonElements.clear();
    };
  });
</script>

<section class="places-filmstrip-shell" aria-labelledby="places-filmstrip-title">
  <div class="places-filmstrip-heading">
    <div class="places-filmstrip-heading-copy">
      <strong id="places-filmstrip-title">{kind === 'cluster' ? 'Photos at this location' : 'Photos in this view'}</strong>
      <span aria-live="polite">{summary}</span>
    </div>
    <button
      class="places-filmstrip-review"
      type="button"
      disabled={!selectedEntry}
      aria-label={selectedEntry ? `Open ${selectedEntry.item.filename} and nearby photographs in Review` : 'Open selected photograph in Review'}
      title={selectedEntry ? 'Open the loaded filmstrip in Review' : 'Select a photograph first'}
      onclick={(event) => selectedEntry && onreview(selectedEntry, event.currentTarget as HTMLElement)}
    >Open selected in Review</button>
  </div>
  <nav bind:this={viewport} class="places-filmstrip" aria-label="Places photographs">
    <ol
      class="places-filmstrip-track"
      style:width={`${filmstripWindow.totalWidth}px`}
      style:min-width="100%"
    >
      <li
        aria-hidden="true"
        class="places-filmstrip-spacer places-filmstrip-before"
        style:width={`${filmstripWindow.beforeWidth}px`}
      ></li>
      {#each renderedIndices as index (items[index].feature_id)}
        {@const entry = items[index]}
        {@const thumbnailRenditions = selectRecipeRenditions(entry.item, ['micro', 'dense', 'catalogue'])}
        <li
          class="places-filmstrip-item"
          aria-posinset={index + 1}
          aria-setsize={items.length}
          style:left={`${index * (REVIEW_FILMSTRIP_ITEM_WIDTH + REVIEW_FILMSTRIP_GAP)}px`}
          style:width={`${REVIEW_FILMSTRIP_ITEM_WIDTH}px`}
        >
          <button
            use:registerButton={index}
            class:current={index === activeIndex}
            type="button"
            aria-label={`Select ${entry.item.filename} on map`}
            aria-current={index === activeIndex ? 'true' : undefined}
            onclick={() => onselect(entry)}
          >
            {#if thumbnailRenditions.derivatives.length}
              <DerivativeRendition
                derivatives={thumbnailRenditions.derivatives}
                formats={thumbnailRenditions.formats}
                alt=""
                loading="lazy"
                decoding="async"
                objectFit="cover"
              />
            {:else}
              <span aria-hidden="true">{index + 1}</span>
            {/if}
          </button>
        </li>
      {/each}
      <li
        aria-hidden="true"
        class="places-filmstrip-spacer places-filmstrip-after"
        style:width={`${filmstripWindow.afterWidth}px`}
      ></li>
    </ol>
  </nav>
</section>

<style>
  .places-filmstrip-shell {
    display: grid;
    gap: 6px;
    min-width: 0;
    margin-top: 14px;
    padding: 10px 0 0;
    border-top: 1px solid var(--line);
  }

  .places-filmstrip-heading {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 10px;
    padding: 0 2px;
    color: var(--ink-muted);
    font-size: 10px;
  }

  .places-filmstrip-heading-copy {
    display: grid;
    min-width: 0;
    gap: 2px;
  }

  .places-filmstrip-heading strong {
    color: var(--ink);
    font-size: 12px;
  }

  .places-filmstrip-heading span {
    text-align: right;
  }

  .places-filmstrip-review {
    flex: 0 0 auto;
    min-height: 44px;
    padding: 5px 9px;
    border: 1px solid var(--line-strong);
    border-radius: 7px;
    color: var(--ink-soft);
    background: var(--paper-raised);
    font: inherit;
    font-size: 10px;
    font-weight: 750;
  }

  .places-filmstrip-review:not(:disabled):hover,
  .places-filmstrip-review:not(:disabled):focus-visible {
    border-color: var(--purple-deep);
    color: var(--ink);
    outline: none;
  }

  .places-filmstrip-review:disabled {
    cursor: not-allowed;
    opacity: .55;
  }

  .places-filmstrip {
    display: block;
    min-width: 0;
    min-height: 64px;
    padding: 4px 0 8px;
    overflow-x: auto;
    overflow-y: hidden;
    scroll-behavior: smooth;
    scrollbar-width: thin;
  }

  .places-filmstrip-track {
    position: relative;
    display: block;
    min-height: 56px;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .places-filmstrip-spacer,
  .places-filmstrip-item {
    position: absolute;
    top: 0;
    height: 56px;
  }

  .places-filmstrip-spacer {
    pointer-events: none;
  }

  .places-filmstrip-before { left: 0; }
  .places-filmstrip-after { right: 0; }

  .places-filmstrip button {
    display: grid;
    width: 100%;
    min-width: 44px;
    height: 56px;
    min-height: 44px;
    place-items: center;
    padding: 0;
    overflow: hidden;
    border: 2px solid transparent;
    border-radius: 7px;
    color: var(--ink-muted);
    background: var(--paper);
    cursor: pointer;
    font: inherit;
  }

  .places-filmstrip button:hover,
  .places-filmstrip button:focus-visible,
  .places-filmstrip button.current {
    border-color: var(--purple-deep);
    color: var(--ink);
    outline: none;
  }

  .places-filmstrip button.current {
    box-shadow: 0 0 0 2px var(--purple-soft);
  }

  .places-filmstrip :global(picture),
  .places-filmstrip :global(img) {
    display: block;
    width: 100%;
    height: 100%;
  }

  .places-filmstrip :global(img) {
    object-fit: cover;
  }

  @media (prefers-reduced-motion: reduce) {
    .places-filmstrip { scroll-behavior: auto; }
  }

  @media (max-width: 620px) {
    .places-filmstrip-heading {
      align-items: flex-start;
      flex-direction: column;
      gap: 2px;
    }

    .places-filmstrip-heading span { text-align: left; }
  }
</style>
