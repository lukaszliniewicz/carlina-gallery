<script lang="ts">
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import Picture from '../ui/Picture.svelte';
  import { moment } from './dates';
  import type { Photo } from './api';
  import type { Tile } from './wall';

  let { tile, href, onopen }: {
    tile: Tile;
    href: string;
    /** Opens the photo above the page. Without a plain click, the browser follows the link as usual. */
    onopen: (photo: Photo) => void;
  } = $props();

  const photo = $derived(tile.photo);
  const alt = $derived(photo.taken ? t.photos.alt(moment(photo.taken, photo.day_only), photo.place) : photo.name);

  function open(event: MouseEvent) {
    if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    onopen(photo);
  }
</script>

<div class="tile" style:left="{tile.left}px" style:top="{tile.top}px" style:width="{tile.width}px" style:height="{tile.height}px">
  <a {href} data-photo={photo.id} onclick={open}><Picture {photo} width={tile.width} {alt} /></a>
  {#if photo.favourite}<span class="heart"><Icon name="heart" /></span>{/if}
</div>

<style>
  .tile {
    position: absolute;
    overflow: hidden;
    background: var(--panel);
  }

  a {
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
</style>
