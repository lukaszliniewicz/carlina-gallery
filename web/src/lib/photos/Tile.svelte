<script lang="ts">
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import Picture from '../ui/Picture.svelte';
  import { moment } from './dates';
  import type { Tile } from './wall';

  let { tile }: { tile: Tile } = $props();

  const photo = $derived(tile.photo);
  const alt = $derived(photo.taken ? t.photos.alt(moment(photo.taken, photo.day_only), photo.place) : photo.name);
</script>

<div class="tile" style:left="{tile.left}px" style:top="{tile.top}px" style:width="{tile.width}px" style:height="{tile.height}px">
  <a href="/photo/{photo.id}"><Picture {photo} width={tile.width} {alt} /></a>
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
