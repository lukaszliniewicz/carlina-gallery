<!-- The years at the edge of the timeline. Dragging along them, or the arrow keys, lead to any month. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { t } from '../text';
  import { undated } from './api';
  import { monthName } from './dates';

  let { marks, at, pixel, onmove, onmonth }: {
    /** Every month, from top to bottom, with its place from 0 to 1. */
    marks: { month: string; at: number }[];
    /** The place that is on the screen. */
    at: number;
    /** How much of it one pixel is. */
    pixel: number;
    onmove: (at: number) => void;
    onmonth: (month: string) => void;
  } = $props();

  let height = $state(0);
  let held = $state(false);
  let focused = $state(false);
  /** Where the pointer is, from 0 to 1. */
  let pointed = $state<number>();

  const monthAt = (place: number) => Math.max(0, marks.findLastIndex((mark) => mark.at <= place + pixel));
  /** The month to which the keys have led last. At the end of the page, several months have the same place. */
  let reached = $state<string>();
  const led = $derived.by(() => {
    const index = marks.findIndex(({ month }) => month === reached);
    return index >= 0 && Math.abs(marks[index].at - at) <= pixel ? index : undefined;
  });
  const present = $derived(led ?? monthAt(at));
  const named = $derived(pointed ?? (focused ? at : undefined));

  // Whoever scrolls away and comes back begins with the month that is on the screen.
  $effect(() => {
    void at;
    untrack(() => {
      if (led === undefined) reached = undefined;
    });
  });

  /** Years where there is room for them, and a dot for months in between. */
  const labels = $derived.by(() => {
    const shown: { key: string; at: number; year?: string }[] = [];
    let year = '';
    let low = -99;
    for (const { month, at: place } of marks) {
      const top = place * height;
      const next = month === undated ? '' : month.slice(0, 4);
      if (next && next !== year && top - low >= 22) {
        shown.push({ key: next, at: place, year: next });
        low = top;
      } else if (next && top - low >= 18 && top - (shown.at(-1)?.at ?? 0) * height >= 9) shown.push({ key: month, at: place });
      year = next;
    }
    return shown;
  });

  function point(event: PointerEvent & { currentTarget: HTMLElement }) {
    const { top, height: tall } = event.currentTarget.getBoundingClientRect();
    pointed = Math.min(1, Math.max(0, (event.clientY - top) / tall));
    if (held) onmove(pointed);
  }

  function hold(event: PointerEvent & { currentTarget: HTMLElement }) {
    held = true;
    event.currentTarget.setPointerCapture(event.pointerId);
    point(event);
  }

  function release() {
    held = false;
    pointed = undefined;
  }

  function key(event: KeyboardEvent) {
    const steps: Record<string, number> = { ArrowDown: 1, ArrowUp: -1, PageDown: 12, PageUp: -12, Home: -marks.length, End: marks.length };
    const step = steps[event.key];
    if (!step) return;
    event.preventDefault();
    reached = marks[Math.min(marks.length - 1, Math.max(0, present + step))].month;
    onmonth(reached);
  }
</script>

<div
  class="rail" class:held bind:clientHeight={height}
  role="slider" tabindex="0" aria-orientation="vertical" aria-label={t.photos.timeline}
  aria-valuemin={0} aria-valuemax={marks.length - 1} aria-valuenow={present} aria-valuetext={monthName(marks[present].month)}
  onpointerdown={hold} onpointermove={point} onpointerup={release} onpointercancel={release}
  onpointerleave={() => { if (!held) pointed = undefined; }} onkeydown={key}
  onfocus={(event) => (focused = event.currentTarget.matches(':focus-visible'))} onblur={() => (focused = false)}
>
  {#each labels as label (label.key)}
    <span class={label.year ? 'year' : 'month'} style:top="{label.at * 100}%">{label.year}</span>
  {/each}
  <span class="here" style:top="{(held && pointed !== undefined ? pointed : at) * 100}%"></span>
  {#if named !== undefined}
    <span class="name" style:top="{named * 100}%">{monthName(marks[pointed === undefined ? present : monthAt(pointed)].month)}</span>
  {/if}
</div>

<style>
  .rail {
    position: fixed;
    top: calc(var(--bar) + 12px);
    right: 0;
    bottom: 20px;
    z-index: 3;
    width: 64px;
    cursor: pointer;
    touch-action: none;
    user-select: none;
  }

  .rail:focus-visible {
    outline: none;
  }

  .rail:focus-visible .here {
    outline: 3px solid var(--thistle);
    outline-offset: 3px;
  }

  span {
    position: absolute;
    right: 16px;
    transform: translateY(-50%);
    pointer-events: none;
  }

  .year {
    padding: 2px 0;
    color: var(--quiet);
    background: var(--ground);
    font-size: 14px;
    font-weight: 600;
    line-height: 1.2;
  }

  .month {
    width: 5px;
    height: 5px;
    border-radius: 50%;
    background: var(--line);
  }

  .here {
    right: 0;
    width: 10px;
    height: 26px;
    border-radius: 4px 0 0 4px;
    background: var(--thistle);
  }

  .name {
    right: 60px;
    padding: 8px 12px;
    border-radius: 8px;
    color: var(--ground);
    background: var(--ink);
    font-weight: 600;
    white-space: nowrap;
  }

  /* On a phone there is no room beside the photos: only the handle is there, and it can be dragged. */
  @media (max-width: 700px) {
    .rail {
      bottom: calc(86px + env(safe-area-inset-bottom));
      width: 0;
      margin-block: 24px;
    }

    .year,
    .month {
      display: none;
    }

    .here {
      width: 30px;
      height: 64px;
      background: linear-gradient(var(--thistle) 0 0) right / 7px 44px no-repeat;
      pointer-events: auto;
    }

    .held .here {
      background-size: 12px 56px;
    }

    .name {
      right: 40px;
    }
  }
</style>
