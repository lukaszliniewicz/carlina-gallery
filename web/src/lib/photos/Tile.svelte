<script lang="ts">
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import Picture from '../ui/Picture.svelte';
  import { moment } from './dates';
  import type { Photo } from './api';
  import type { Tile } from './wall';

  let { tile, href, stop, chosen, sought = false, choosing, onopen, onpick, oncarry }: {
    tile: Tile;
    href: string;
    /** Tab reaches this photo. */
    stop: boolean;
    chosen: boolean;
    /** Somebody has come here for this photo. */
    sought?: boolean;
    /** Some photo is chosen, so a click chooses too and does not open. */
    choosing: boolean;
    /** Opens the photo above the page. Without a plain click, the browser follows the link as usual. */
    onopen: (photo: Photo) => void;
    /** With `stretch`, everything from the last chosen photo to this one. */
    onpick: (photo: Photo, stretch: boolean) => void;
    /** Somebody begins to drag the photo with a mouse. */
    oncarry?: (photo: Photo, event: DragEvent) => void;
  } = $props();

  const photo = $derived(tile.photo);
  const alt = $derived(photo.taken ? t.photos.alt(moment(photo.taken, photo.day_only), photo.place) : photo.name);

  // A finger that stays on a photo chooses it.
  let touched = false;
  let held = false;
  let press: ReturnType<typeof setTimeout> | undefined;

  function down({ pointerType }: PointerEvent) {
    touched = pointerType === 'touch';
    held = false;
    if (!touched) return;
    press = setTimeout(() => {
      held = true;
      onpick(photo, false);
    }, 450);
  }

  function click(event: MouseEvent) {
    clearTimeout(press);
    // The click after a long touch. Enter on the keyboard has no number of clicks.
    if (held && event.detail) event.preventDefault();
    else if (choosing) {
      event.preventDefault();
      onpick(photo, event.shiftKey);
    } else if (event.button === 0 && !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) {
      event.preventDefault();
      onopen(photo);
    }
  }
</script>

<div class={['tile', { chosen, sought, choosing }]} style:left="{tile.left}px" style:top="{tile.top}px" style:width="{tile.width}px" style:height="{tile.height}px">
  <a
    {href} tabindex={stop ? 0 : -1} data-photo={photo.id} aria-keyshortcuts="x" onclick={click} onpointerdown={down} onpointerup={() => clearTimeout(press)}
    onpointercancel={() => clearTimeout(press)} oncontextmenu={(event) => { if (touched) event.preventDefault(); }}
    onkeydown={({ key }) => { if (key === 'x') onpick(photo, false); }}
    ondragstart={(event) => { if (oncarry && touched) event.preventDefault(); else oncarry?.(photo, event); }}
  ><Picture {photo} width={tile.width} {alt} /></a>
  <!-- With the keyboard, x does the same. -->
  <button class="tick" type="button" tabindex="-1" aria-label={t.actions.choose(alt)} aria-pressed={chosen} onclick={({ shiftKey }) => onpick(photo, shiftKey)}>
    <i><Icon name="tick" /></i>
  </button>
  {#if photo.favourite}<span class="heart"><Icon name="heart" /></span>{/if}
</div>

<style>
  .tile {
    position: absolute;
    overflow: hidden;
    background: var(--panel);
    user-select: none;
    -webkit-touch-callout: none;
  }

  a {
    /* The keyboard brings it below the bar. */
    scroll-margin: calc(var(--bar) + 44px) 0 24px;
    display: block;
    height: 100%;
    text-decoration: none;
  }

  a:focus-visible {
    outline-offset: -3px;
  }

  .heart {
    position: absolute;
    right: 7px;
    bottom: 7px;
    color: #fff;
    filter: drop-shadow(0 1px 2px #000a);
    pointer-events: none;
  }

  .heart :global(svg) {
    width: 18px;
    height: 18px;
    fill: currentColor;
  }

  .tick {
    position: absolute;
    top: 0;
    left: 0;
    z-index: 1;
    display: grid;
    width: 44px;
    height: 44px;
    opacity: 0;
    place-items: center;
  }

  .tick i {
    display: grid;
    width: 24px;
    height: 24px;
    border: 2px solid #fff;
    border-radius: 50%;
    color: transparent;
    /* The ring can be seen on a bright photo too. */
    background: #0006;
    box-shadow: 0 0 3px #000a;
    place-items: center;
  }

  .tick :global(svg) {
    width: 15px;
    height: 15px;
    stroke-width: 3.2;
  }

  .choosing .tick {
    opacity: 1;
  }

  @media (hover: hover) {
    .tile:hover .tick {
      opacity: 1;
    }
  }

  .chosen {
    background: var(--thistle-soft);
  }

  .chosen a {
    padding: 10px;
  }

  .chosen .tick i {
    border-color: var(--thistle);
    color: var(--on-thistle);
    background: var(--thistle);
    box-shadow: none;
  }

  .chosen .heart {
    right: 16px;
    bottom: 14px;
  }

  .sought::after {
    content: '';
    position: absolute;
    inset: 0;
    border: 4px solid var(--thistle);
    opacity: 0;
    animation: sought 3s;
    pointer-events: none;
  }

  @keyframes sought {
    0%,
    60% {
      opacity: 1;
    }
  }

  @media (max-width: 700px) {
    .chosen a {
      padding: 7px;
    }
  }
</style>
