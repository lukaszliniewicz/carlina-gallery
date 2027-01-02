<!--
  A wall of photos, newest first. The page is as tall as all of them from the start, but only what is near the screen is
  loaded and drawn. When a guess turns out to be wrong, the photos on the screen stay where they are.
-->
<script lang="ts">
  import { snapshot } from '$app/navigation';
  import { page } from '$app/state';
  import { tick, untrack } from 'svelte';
  import { anchorAt, arrange, between, find, isLoaded, monthAt, spans, topOf, type Anchor, type Place } from './places';
  import { dayOf, monthOf, withoutMonths, type Photo } from './api';
  import type { Chosen } from './chosen.svelte';
  import { dayName } from './dates';
  import type { PhotoList } from './list.svelte';
  import Rail from './Rail.svelte';
  import Tile from './Tile.svelte';
  import Icon from '../ui/Icon.svelte';
  import { t } from '../text';
  import { frameFor, whereabouts, type Day } from './wall';

  let { list, chosen, choosing: always = false, hrefOf, onopen, onpick, oncarry, month = $bindable() }: {
    list: PhotoList;
    chosen: Chosen;
    /** A click chooses a photo from the start, and does not open it. */
    choosing?: boolean;
    hrefOf: (photo: Photo) => string;
    onopen: (photo: Photo) => void;
    /** Does something else with a photo than to choose it, while photos are chosen. */
    onpick?: (photo: Photo) => void;
    /** Begins to drag photos to another folder. */
    oncarry?: (photo: Photo, event: DragEvent) => void;
    /** The month at the top of the screen. */
    month?: string;
  } = $props();

  const dateOf = (photo: Photo) => dayOf(photo, list.question);

  let wall = $state<HTMLElement>();
  let width = $state(0);
  let screen = $state(0);
  /** The place in the wall at the top of the screen, below the bar. What is drawn follows it in larger steps. */
  let at = $state(0);
  let step = $state(0);
  let bar = 0;
  /** Where this page has scrolled to by itself. */
  let put = 0;
  /** Where the wall begins on the page. */
  let begins: number | undefined;

  // An order by hand has no days, so it needs no room for them.
  const withDays = $derived(!withoutMonths(list.question));
  const frame = $derived({ ...frameFor(width), ...(withDays ? {} : { head: 0 }) });
  const places = $derived(width ? arrange(list, frame, dateOf) : []);
  const height = $derived((places.at(-1)?.top ?? 0) + (places.at(-1)?.height ?? 0));
  const shown = $derived(between(places, step - screen, step + 2 * screen));
  const range = $derived(Math.max(1, height - screen));
  const marks = $derived(places.flatMap(spans).map((span) => ({ month: span.month, at: Math.min(1, span.top / range) })));

  function look() {
    if (!wall) return;
    screen = window.innerHeight - bar;
    const { top } = wall.getBoundingClientRect();
    const now = Math.round(top + window.scrollY);
    const moved = now - (begins ?? now);
    begins = now;
    at = bar - top;
    // Something above the photos has appeared or gone. They stay where they are, unless somebody is at the very top.
    if (moved && at + moved > 0) {
      window.scrollBy({ top: moved, behavior: 'instant' });
      at += moved;
    } else put -= moved;
    if (Math.abs(at - step) > screen / 4) step = at;
  }

  function scrolled() {
    look();
    if (Math.abs(at - put) > 40) wished = awaited = sought = undefined;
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

  $effect(() => {
    const page = wall?.closest('main');
    if (!page) return;
    const watching = new ResizeObserver(look);
    watching.observe(page);
    return () => watching.disconnect();
  });

  // The places before the last change, to find what was on the screen then.
  let before: Place[] = [];
  let wished: Anchor | undefined = page.state.at;
  /** A photo that gets the keyboard as soon as it is laid out. */
  let awaited = page.state.at?.photo;
  /** The photo for which somebody came here. It stands out for a moment. */
  let sought = $state(page.state.at?.photo);

  $effect(() => {
    const now = places;
    untrack(() => {
      if (!now.length) return;
      // The browser may have moved the page already, because it was shorter for a moment.
      const anchor = wished ?? (at > 0 ? anchorAt(before, at) : undefined);
      before = now;
      look();
      const place = anchor ? find(now, anchor, list.question.oldestFirst) : at;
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
      if (before.length) return;
      wished = anchor;
      awaited = sought = undefined;
    }
  });

  const choosing = $derived(always || chosen.count > 0);
  const pick = (photo: Photo, stretch: boolean) => (onpick ? onpick(photo) : void chosen.pick(photo, stretch));

  /** All photos of a day, also those that are not drawn. */
  const photosOn = ({ wall: whole }: Place, { date }: Day) =>
    whole?.days.filter((day) => day.date === date).flatMap(({ tiles }) => tiles.map(({ photo }) => photo)) ?? [];

  /** The photo that had the keyboard last. */
  let last = $state<string>();
  // Tab reaches one photo, from which the arrows lead to all others, and the next Tab leaves them.
  const stop = $derived.by(() => {
    const drawn = shown.flatMap(({ place, days }) => days.flatMap((day) => day.tiles.map(({ photo, top }) => ({ id: photo.id, top: place.top + day.top + top }))));
    return drawn.some(({ id }) => id === last) ? last : (drawn.find(({ top }) => top >= step) ?? drawn[0])?.id;
  });

  /** X with the shift key is for the whole day. */
  function choose(event: KeyboardEvent) {
    if (!withDays || event.key !== 'X' || !event.shiftKey || !(event.target instanceof HTMLElement)) return;
    const id = event.target.dataset.photo;
    for (const { place, days } of shown) {
      const day = days.find(({ tiles }) => tiles.some(({ photo }) => photo.id === id));
      if (day) chosen.mark(photosOn(place, day), !photosOn(place, day).every((photo) => chosen.has(photo.id)));
    }
  }

  /** The arrows lead from one photo to the photo beside, above or below it. */
  function walk(event: KeyboardEvent) {
    const way = { ArrowLeft: -1, ArrowRight: 1, ArrowUp: -1, ArrowDown: 1 }[event.key];
    const from = event.target instanceof Element ? event.target.closest<HTMLElement>('[data-photo]') : null;
    if (!way || !from || !wall?.contains(from) || event.altKey || event.ctrlKey || event.metaKey) return;
    const all = [...wall.querySelectorAll<HTMLElement>('[data-photo]')].map((link) => {
      const { top, left, width: wide } = link.getBoundingClientRect();
      return { link, top: Math.round(top), left, middle: left + wide / 2 };
    }).sort((one, other) => one.top - other.top || one.left - other.left);
    const here = all.findIndex(({ link }) => link === from);
    let to = all.at(here + way);
    if (event.key === 'ArrowUp' || event.key === 'ArrowDown') {
      const rows = all.filter(({ top }) => (top - all[here].top) * way > 1);
      const row = rows.at(way > 0 ? 0 : -1)?.top;
      const away = ({ middle }: { middle: number }) => Math.abs(middle - all[here].middle);
      to = rows.filter(({ top }) => top === row).sort((one, other) => away(one) - away(other))[0];
    } else if (here + way < 0) to = undefined;
    event.preventDefault();
    to?.link.focus();
  }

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
      goTo(find(places, wished, list.question.oldestFirst));
      return;
    }
    if (found.top < at || found.top + found.height > at + screen) goTo(found.top + found.height / 2 - screen / 2);
    await tick();
    wall?.querySelector<HTMLElement>(`[data-photo="${CSS.escape(photo)}"]`)?.focus({ preventScroll: true });
  }
</script>

<svelte:window onscroll={scrolled} onresize={look} onkeydown={walk} />

<div class="timeline" style:--row="{frame.row}px" style:--gap="{frame.gap}px">
  <!-- svelte-ignore a11y_no_static_element_interactions (only follows what happens to the photos) -->
  <div
    class="wall" bind:this={wall} bind:clientWidth={width} style:height="{height}px" onkeydown={choose}
    onfocusin={({ target }) => { if (target instanceof HTMLElement) last = target.dataset.photo ?? last; }}
  >
    {#each shown as { place, days } (place.block.key)}
      <div class={['block', { waits: !place.wall }]} style:top="{place.top}px" style:height="{place.height}px">
        {#each days as day (day.date)}
          {@const all = chosen.count > 0 && photosOn(place, day).every(({ id }) => chosen.has(id))}
          <section style:left="{day.left}px" style:top="{day.top}px" style:width="{day.width}px">
            {#if withDays}<h2 class={{ first: !day.left, choosing }}>
              <button
                type="button" tabindex="-1" aria-pressed={all} aria-label={t.actions.chooseDay(dayName(day.date, 300))}
                onclick={() => chosen.mark(photosOn(place, day), !all)}
              ><Icon name="tick" /></button>{dayName(day.date, day.width)}{#if day.width > 250}<span>{whereabouts(day)}</span>{/if}
            </h2>{/if}
            {#each day.tiles as tile (tile.photo.id)}
              <Tile {tile} href={hrefOf(tile.photo)} stop={tile.photo.id === stop} chosen={chosen.has(tile.photo.id)} sought={tile.photo.id === sought} {choosing} {onopen} onpick={pick} {oncarry} />
            {/each}
          </section>
        {/each}
      </div>
    {/each}
  </div>
</div>
{#if marks.length > 1 && height > screen}
  <Rail {marks} at={Math.min(1, Math.max(0, at / range))} pixel={1 / range} onmove={(place) => goTo(place * range)} onmonth={(name) => goTo(find(places, { month: name, share: 0 }, list.question.oldestFirst))} />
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

  h2 button {
    position: absolute;
    display: grid;
    flex: none;
    width: 24px;
    height: 24px;
    border: 2px solid var(--quiet);
    border-radius: 50%;
    color: transparent;
    opacity: 0;
    pointer-events: none;
    place-items: center;
  }

  h2 button :global(svg) {
    width: 14px;
    height: 14px;
    stroke-width: 3.4;
  }

  h2 [aria-pressed='true'] {
    border-color: var(--thistle);
    color: var(--on-thistle);
    background: var(--thistle);
  }

  h2 button:focus-visible,
  .choosing button {
    position: static;
    opacity: 1;
    pointer-events: auto;
  }

  h2 button:focus-visible {
    outline-offset: 0;
  }

  @media (hover: hover) {
    section:hover h2 button {
      position: static;
      opacity: 1;
      pointer-events: auto;
    }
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
