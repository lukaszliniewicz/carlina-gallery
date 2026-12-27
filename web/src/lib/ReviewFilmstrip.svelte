<script lang="ts">
  import { onMount, tick } from 'svelte';

  import { selectRecipeRenditions } from './derivative-renditions';
  import {
    calculateReviewFilmstripWindow,
    calculateReviewFilmstripVerticalWindow,
    normalizeReviewFilmstripIndex,
    REVIEW_FILMSTRIP_GAP,
    REVIEW_FILMSTRIP_ITEM_WIDTH,
    REVIEW_FILMSTRIP_SIDE_GAP,
    REVIEW_FILMSTRIP_SIDE_ITEM_HEIGHT,
    REVIEW_FILMSTRIP_SIDE_ITEM_WIDTH,
    type ReviewFilmstripWindow,
    type ReviewFilmstripPosition,
    type ReviewFilmstripVerticalWindow
  } from './review-filmstrip';
  import type { TimelineItem } from './gallery';
  import DerivativeRendition from './DerivativeRendition.svelte';

  let {
    items,
    selectedIndex,
    thumbnailLabel,
    onselect,
    position = 'bottom',
    sideAvailable = false
  }: {
    items: TimelineItem[];
    selectedIndex: number;
    thumbnailLabel: (item: TimelineItem, index: number) => string;
    onselect: (index: number) => void;
    position?: ReviewFilmstripPosition;
    sideAvailable?: boolean;
  } = $props();

  let viewport = $state<HTMLElement>();
  let viewportWidth = $state(0);
  let viewportHeight = $state(0);
  let scrollLeft = $state(0);
  let scrollTop = $state(0);
  const isSide = $derived(position === 'side' && sideAvailable);
  const activeIndex = $derived(normalizeReviewFilmstripIndex(selectedIndex, items.length));
  const horizontalWindow = $derived<ReviewFilmstripWindow>(
    calculateReviewFilmstripWindow(items.length, viewportWidth, scrollLeft, activeIndex)
  );
  const verticalWindow = $derived<ReviewFilmstripVerticalWindow>(
    calculateReviewFilmstripVerticalWindow(items.length, viewportHeight, scrollTop, activeIndex)
  );
  const filmstripWindow = $derived(isSide ? verticalWindow : horizontalWindow);
  const extentBefore = $derived(isSide ? verticalWindow.beforeHeight : horizontalWindow.beforeWidth);
  const extentAfter = $derived(isSide ? verticalWindow.afterHeight : horizontalWindow.afterWidth);
  const totalExtent = $derived(isSide ? verticalWindow.totalHeight : horizontalWindow.totalWidth);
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
  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Non-reactive request/timer/DOM bookkeeping; visible state is published separately.
  const buttonElements = new Map<number, HTMLButtonElement>();
  let animationFrame: number | null = null;
  let revealGeneration = 0;
  let dragging = $state(false);
  let drag: { pointer: number; start: number; scroll: number; moved: boolean } | null = null;
  let suppressClick = false;

  function startDrag(event: PointerEvent) {
    if (!viewport || event.pointerType !== 'mouse' || event.button !== 0) return;
    suppressClick = false;
    drag = { pointer: event.pointerId, start: isSide ? event.clientY : event.clientX,
      scroll: isSide ? viewport.scrollTop : viewport.scrollLeft, moved: false };
  }

  function moveDrag(event: PointerEvent) {
    if (!viewport || !drag || event.pointerId !== drag.pointer) return;
    const delta = (isSide ? event.clientY : event.clientX) - drag.start;
    if (!drag.moved && Math.abs(delta) < 6) return;
    if (!drag.moved) {
      drag.moved = true;
      dragging = true;
      viewport.setPointerCapture(event.pointerId);
    }
    event.preventDefault();
    // Set inline during the gesture so smooth scrolling and snap cannot race
    // pointer movement before Svelte has applied the dragging class.
    viewport.style.scrollBehavior = 'auto';
    viewport.style.scrollSnapType = 'none';
    if (isSide) viewport.scrollTop = drag.scroll - delta;
    else viewport.scrollLeft = drag.scroll - delta;
    scheduleWindowUpdate();
  }

  function endDrag(event: PointerEvent) {
    if (!viewport || !drag || event.pointerId !== drag.pointer) return;
    suppressClick = drag.moved && event.type === 'pointerup';
    drag = null;
    dragging = false;
    if (viewport.hasPointerCapture(event.pointerId)) viewport.releasePointerCapture(event.pointerId);
    viewport.style.removeProperty('scroll-behavior');
    viewport.style.removeProperty('scroll-snap-type');
  }

  function filmstripClick(event: MouseEvent) {
    if (!suppressClick || event.detail === 0) return;
    suppressClick = false;
    event.preventDefault();
    event.stopPropagation();
  }

  function scrollFilmstrip(event: WheelEvent) {
    if (!viewport || isSide || event.ctrlKey || Math.abs(event.deltaX) >= Math.abs(event.deltaY) ||
      viewport.scrollWidth <= viewport.clientWidth) return;
    event.preventDefault();
    const scale = event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? viewport.clientWidth : 1;
    viewport.scrollLeft += event.deltaY * scale;
  }

  function updateWindow() {
    if (!viewport) return;
    viewportWidth = viewport.clientWidth;
    viewportHeight = viewport.clientHeight;
    scrollLeft = viewport.scrollLeft;
    scrollTop = viewport.scrollTop;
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
    if (generation !== revealGeneration || !viewport) return;
    const button = buttonElements.get(index);
    if (!button) return;
    // The button is nested inside the positioned list item, so its own
    // offsetLeft is relative to that list item (normally zero). Measure the
    // track-coordinate wrapper while leaving focus on the initiating button.
    const item = button.closest<HTMLElement>('.review-filmstrip-item');
    if (!item) return;
    const start = isSide ? item.offsetTop : item.offsetLeft;
    const extent = isSide ? item.offsetHeight : item.offsetWidth;
    const visibleStart = isSide ? viewport.scrollTop : viewport.scrollLeft;
    const visibleExtent = isSide ? viewport.clientHeight : viewport.clientWidth;
    const visibleEnd = visibleStart + visibleExtent;
    if (start >= visibleStart && start + extent <= visibleEnd) return;
    const centered = start - Math.max(0, (visibleExtent - extent) / 2);
    if (isSide) {
      const maximum = Math.max(0, viewport.scrollHeight - viewport.clientHeight);
      viewport.scrollTo({ top: Math.min(maximum, Math.max(0, centered)), behavior: 'smooth' });
    } else {
      const maximum = Math.max(0, viewport.scrollWidth - viewport.clientWidth);
      viewport.scrollTo({ left: Math.min(maximum, Math.max(0, centered)), behavior: 'smooth' });
    }
  }

  $effect(() => {
    void items.length;
    void activeIndex;
    void isSide;
    if (viewport) {
      // Calculate synchronously so a keyboard or button selection renders its
      // active thumbnail before the asynchronous scroll reveal runs.
      updateWindow();
    }
    void revealSelected(activeIndex);
  });

  onMount(() => {
    if (!viewport) return;
    const onViewportChange = () => scheduleWindowUpdate();
    viewport.addEventListener('scroll', onViewportChange, { passive: true });
    viewport.addEventListener('pointerdown', startDrag);
    viewport.addEventListener('click', filmstripClick, true);
    viewport.addEventListener('wheel', scrollFilmstrip, { passive: false });
    window.addEventListener('pointermove', moveDrag);
    window.addEventListener('pointerup', endDrag);
    window.addEventListener('pointercancel', endDrag);
    window.addEventListener('resize', onViewportChange);
    const observer = typeof ResizeObserver === 'function' ? new ResizeObserver(onViewportChange) : null;
    observer?.observe(viewport);
    updateWindow();

    return () => {
      viewport?.removeEventListener('scroll', onViewportChange);
      viewport?.removeEventListener('pointerdown', startDrag);
      viewport?.removeEventListener('click', filmstripClick, true);
      viewport?.removeEventListener('wheel', scrollFilmstrip);
      window.removeEventListener('pointermove', moveDrag);
      window.removeEventListener('pointerup', endDrag);
      window.removeEventListener('pointercancel', endDrag);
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

<section class:review-filmstrip-side={isSide} class="review-filmstrip-shell">
  <nav bind:this={viewport} class="review-filmstrip" class:dragging aria-label="Loaded photographs">
  <ol
    class="review-filmstrip-track"
    style:width={isSide ? '100%' : `${totalExtent}px`}
    style:height={isSide ? `${totalExtent}px` : '48px'}
    style:min-width="100%"
    style:min-height="100%"
  >
    <li
      aria-hidden="true"
      class="review-filmstrip-spacer review-filmstrip-before"
      style:width={isSide ? '100%' : `${extentBefore}px`}
      style:height={isSide ? `${extentBefore}px` : '48px'}
    ></li>
    {#each renderedIndices as index (items[index].asset_id)}
      {@const item = items[index]}
      {@const thumbnailRenditions = selectRecipeRenditions(item, ['micro', 'dense', 'catalogue', 'screen', 'lightbox'])}
      <li
        class="review-filmstrip-item"
        aria-posinset={index + 1}
        aria-setsize={items.length}
        style:left={isSide ? '0' : `${index * (REVIEW_FILMSTRIP_ITEM_WIDTH + REVIEW_FILMSTRIP_GAP)}px`}
        style:top={isSide ? `${index * (REVIEW_FILMSTRIP_SIDE_ITEM_HEIGHT + REVIEW_FILMSTRIP_SIDE_GAP)}px` : '0'}
        style:width={`${isSide ? REVIEW_FILMSTRIP_SIDE_ITEM_WIDTH : REVIEW_FILMSTRIP_ITEM_WIDTH}px`}
        style:height={`${isSide ? REVIEW_FILMSTRIP_SIDE_ITEM_HEIGHT : 48}px`}
      >
        <button
          use:registerButton={index}
          class:current={index === activeIndex}
          type="button"
          aria-label={thumbnailLabel(item, index)}
          aria-current={index === activeIndex ? 'true' : undefined}
          onclick={() => onselect(index)}
        >
          {#if thumbnailRenditions.derivatives.length}
            <DerivativeRendition
              derivatives={thumbnailRenditions.derivatives}
              formats={thumbnailRenditions.formats}
              alt=""
              loading="lazy"
              decoding="async"
            />
          {:else}
            <span aria-hidden="true">{index + 1}</span>
          {/if}
        </button>
      </li>
    {/each}
    <li
      aria-hidden="true"
      class="review-filmstrip-spacer review-filmstrip-after"
      style:width={isSide ? '100%' : `${extentAfter}px`}
      style:height={isSide ? `${extentAfter}px` : '48px'}
    ></li>
  </ol>
  </nav>
</section>

<style>
  .review-filmstrip-shell {
    display: grid;
    min-width: 0;
    min-height: 0;
  }

  .review-filmstrip {
    display: block;
    min-height: 0;
    min-width: 0;
    padding: 10px clamp(10px, 2vw, 24px);
    box-sizing: border-box;
    overflow-x: auto;
    overflow-y: hidden;
    background: color-mix(in srgb, var(--paper-raised) 96%, var(--purple-soft));
    scroll-snap-type: x proximity;
    scroll-behavior: smooth;
    overscroll-behavior: contain;
    scrollbar-width: thin;
    scrollbar-color: transparent transparent;
    user-select: none;
  }

  .review-filmstrip:hover, .review-filmstrip:focus-within { scrollbar-color: var(--ink-faint) transparent; }
  .review-filmstrip::-webkit-scrollbar { width: 6px; height: 6px; }
  .review-filmstrip::-webkit-scrollbar-thumb { border-radius: 3px; background: transparent; }
  .review-filmstrip:hover::-webkit-scrollbar-thumb, .review-filmstrip:focus-within::-webkit-scrollbar-thumb { background: var(--ink-faint); }
  .review-filmstrip.dragging, .review-filmstrip.dragging button { cursor: grabbing; }
  .review-filmstrip.dragging { scroll-snap-type: none; scroll-behavior: auto; }

  .review-filmstrip-side {
    grid-template-rows: minmax(0, 1fr);
    border-left: 1px solid var(--line);
  }

  .review-filmstrip-side .review-filmstrip {
    padding: 10px 8px;
    overflow-x: hidden;
    overflow-y: auto;
    scroll-snap-type: y proximity;
  }

  .review-filmstrip-track {
    position: relative;
    display: block;
    height: 48px;
    margin: 0;
    padding: 0;
    box-sizing: border-box;
    list-style: none;
  }

  .review-filmstrip-spacer {
    position: absolute;
    top: 0;
    height: 48px;
    margin: 0;
    padding: 0;
    pointer-events: none;
    list-style: none;
  }

  .review-filmstrip-before { left: 0; }
  .review-filmstrip-after { right: 0; }

  .review-filmstrip-item {
    position: absolute;
    top: 0;
    width: 64px;
    height: 48px;
    margin: 0;
    padding: 0;
    list-style: none;
    scroll-snap-align: start;
  }

  .review-filmstrip-side .review-filmstrip-track {
    height: 100%;
  }

  .review-filmstrip-side .review-filmstrip-item {
    width: min(100%, 96px);
    height: 64px;
  }

  .review-filmstrip button {
    display: block;
    flex: 0 0 64px;
    width: 64px;
    height: 48px;
    padding: 0;
    overflow: hidden;
    border: 2px solid transparent;
    border-radius: 8px;
    color: var(--ink-muted);
    background: var(--paper);
    cursor: pointer;
    transition: border-color 160ms ease, box-shadow 160ms ease, transform 160ms ease;
  }

  .review-filmstrip-side .review-filmstrip button {
    width: min(100%, 96px);
    height: 64px;
  }

  .review-filmstrip button:hover,
  .review-filmstrip button:focus-visible,
  .review-filmstrip button.current {
    border-color: var(--purple-deep);
    box-shadow: 0 0 0 2px color-mix(in srgb, var(--purple-soft) 78%, transparent);
  }

  .review-filmstrip button:hover {
    transform: translateY(-1px);
  }

  .review-filmstrip :global(img) {
    display: block;
    width: 100%;
    height: 100%;
    object-fit: cover;
  }

  @media (prefers-reduced-motion: reduce) {
    .review-filmstrip { scroll-behavior: auto; }
    .review-filmstrip button { transition: none; }
  }
</style>
