<!--
  A wall of photos, newest first. The page is as tall as all of them from the start, but only what is near the screen is
  loaded and drawn. When a guess turns out to be wrong, the photos on the screen stay where they are.
-->
<script lang="ts">
  import { snapshot } from '$app/navigation';
  import { page } from '$app/state';
  import { tick, untrack } from 'svelte';
  import { anchorAt, arrange, between, find, isLoaded, monthAt, spans, topOf, type Anchor, type Place } from './places';
  import { monthOf, type Photo } from './api';
  import { dayName } from './dates';
  import type { PhotoList } from './list.svelte';
  import Rail from './Rail.svelte';
  import Tile from './Tile.svelte';
  import { frameFor, whereabouts } from './wall';

  let { list, hrefOf, onopen, month = $bindable() }: {
    list: PhotoList;
    hrefOf: (photo: Photo) => string;
    onopen: (photo: Photo) => void;
    /** The month at the top of the screen. */
    month?: string;
  } = $props();

  const dateOf = $derived(list.question.sort === 'added'
    ? (photo: Photo) => photo.added.slice(0, 10)
    : (photo: Photo) => photo.taken?.slice(0, 10) ?? '');

  let wall = $state<HTMLElement>();
  let width = $state(0);
  let screen = $state(0);
  /** The place in the wall at the top of the screen, below the bar. What is drawn follows it in larger steps. */
  let at = $state(0);
  let step = $state(0);
  let bar = 0;

  const frame = $derived(frameFor(width));
  const places = $derived(width ? arrange(list, frame, dateOf) : []);
  const height = $derived((places.at(-1)?.top ?? 0) + (places.at(-1)?.height ?? 0));
  const shown = $derived(between(places, step - screen, step + 2 * screen));
  const range = $derived(Math.max(1, height - screen));
  const marks = $derived(places.flatMap(spans).map((span) => ({ month: span.month, at: Math.min(1, span.top / range) })));

  function look() {
    if (!wall) return;
    screen = window.innerHeight - bar;
    at = bar - wall.getBoundingClientRect().top;
    if (Math.abs(at - step) > screen / 4) step = at;
  }

  function scrolled() {
    look();
    if (Math.abs(at - put) > 40) wished = awaited = undefined;
  }

  function goTo(place: number) {
    window.scrollBy({ top: place - at, behavior: 'instant' });
    look();
    put = at;
  }

  $effect(() => {
    bar = parseFloat(getComputedStyle(document.documentElement).getPropertyValue('--bar')) || 0;
    look();
  });

  // The places before the last change, to find what was on the screen then.
  let before: Place[] = [];
  let wished: Anchor | undefined = page.state.at;
  /** Where this page has scrolled to by itself. */
  let put = 0;
  /** A photo that gets the keyboard as soon as it is laid out. */
  let awaited: string | undefined;

  $effect(() => {
    const now = places;
    untrack(() => {
      if (!now.length) return;
      // The browser may have moved the page already, because it was shorter for a moment.
      const anchor = wished ?? (at > 0 ? anchorAt(before, at) : undefined);
      before = now;
      look();
      const place = anchor ? find(now, anchor) : at;
      if (Math.abs(place - at) > 0.5) goTo(place);
      // A wish for a photo holds until its month is there, and ends when somebody scrolls away.
      if (!wished?.photo || isLoaded(now, wished.month)) wished = undefined;
      if (awaited && topOf(now, awaited)) void reveal(awaited);
    });
  });

  $effect(() => {
    month = monthAt(places, at + 40);
  });

  // While somebody rushes through the years, nothing is loaded that they only pass.
  let soon: ReturnType<typeof setTimeout> | undefined;
  $effect(() => {
    const near = between(places, step - screen, step + 2 * screen).map(({ place }) => place.block);
    const here = places.findLast(({ top }) => top <= step)?.block;
    near.sort((a, b) => Number(b === here) - Number(a === here));
    clearTimeout(soon);
    soon = setTimeout(() => list.want(near), 80);
    return () => clearTimeout(soon);
  });

  // For the way back to this page, and for loading it again.
  snapshot<Anchor | undefined>({
    id: 'timeline',
    capture: () => (at > 0 ? anchorAt(places, at) : undefined),
    restore: (anchor) => {
      if (!before.length) wished = anchor;
    }
  });

  /** Brings a photo into view if it is not, and the keyboard to it. */
  export async function reveal(photo: string) {
    const found = topOf(places, photo);
    awaited = undefined;
    if (!found) {
      const known = list.around(photo, 0)?.photo;
      if (!known) return;
      // Other months that are laid out together with its own are still on their way.
      awaited = photo;
      wished = { month: monthOf(known, list.question), share: 0, photo, below: -screen / 3 };
      goTo(find(places, wished));
      return;
    }
    if (found.top < at || found.top + found.height > at + screen) goTo(found.top + found.height / 2 - screen / 2);
    await tick();
    wall?.querySelector<HTMLElement>(`[data-photo="${CSS.escape(photo)}"]`)?.focus({ preventScroll: true });
  }
</script>

<svelte:window onscroll={scrolled} onresize={look} />

<div class="timeline" style:--row="{frame.row}px" style:--gap="{frame.gap}px">
  <div class="wall" bind:this={wall} bind:clientWidth={width} style:height="{height}px">
    {#each shown as { place, days } (place.block.key)}
      <div class={['block', { waits: !place.wall }]} style:top="{place.top}px" style:height="{place.height}px">
        {#each days as day (day.date)}
          <section style:left="{day.left}px" style:top="{day.top}px" style:width="{day.width}px">
            <h2 class={{ first: !day.left }}>{dayName(day.date, day.width)}{#if day.width > 250}<span>{whereabouts(day)}</span>{/if}</h2>
            {#each day.tiles as tile (tile.photo.id)}<Tile {tile} href={hrefOf(tile.photo)} {onopen} />{/each}
          </section>
        {/each}
      </div>
    {/each}
  </div>
</div>
{#if marks.length > 1 && height > screen}
  <Rail {marks} at={Math.min(1, Math.max(0, at / range))} pixel={1 / range} onmove={(place) => goTo(place * range)} onmonth={(name) => goTo(find(places, { month: name, share: 0 }))} />
{/if}

<style>
  .timeline {
    padding: 4px 72px 120px 8px;
    /* This page keeps its place by itself. */
    overflow-anchor: none;
  }

  .wall {
    position: relative;
  }

  .block,
  section {
    position: absolute;
  }

  .block {
    width: 100%;
  }

  /* Rows of the usual height until the photos are there */
  .waits::before {
    content: '';
    position: absolute;
    inset: 34px 0 16px;
    background: repeating-linear-gradient(var(--panel) 0 var(--row), transparent var(--row) calc(var(--row) + var(--gap)));
  }

  h2 {
    display: flex;
    align-items: center;
    height: 34px;
    gap: 8px;
    overflow: hidden;
    font: 600 16px/1 var(--text);
    letter-spacing: 0;
    white-space: nowrap;
  }

  h2 span {
    overflow: hidden;
    color: var(--quiet);
    font-weight: 400;
    line-height: 1.3;
    text-overflow: ellipsis;
  }

  @media (max-width: 700px) {
    .timeline {
      padding: 2px 0 80px;
    }

    .first {
      padding-left: 10px;
    }
  }
</style>
