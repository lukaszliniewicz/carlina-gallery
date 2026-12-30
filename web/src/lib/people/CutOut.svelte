<!-- A part of a photo, cut out of its preview. It fills the square around it. -->
<script lang="ts">
  import type { Photo } from '../photos/api';
  import { squareAround } from '../photos/zoom';
  import { pictureChoices, previewStore, previewURL } from '../previews.svelte';
  import { previewed } from '../ui/picture';
  import type { Area } from './api';

  let { photo, area }: { photo: Photo; area: Area } = $props();

  const square = $derived(squareAround(area, photo));
  const picture = $derived(pictureChoices(previewStore.of(previewed(photo)), 'viewer').at(-1));
</script>

<span>
  {#if picture}
    <img
      src={previewURL(picture)} alt="" draggable="false"
      style:width="{100 / square.width}%" style:height="{100 / square.height}%"
      style:left="{(-100 * square.x) / square.width}%" style:top="{(-100 * square.y) / square.height}%"
    />
  {/if}
</span>

<style>
  span {
    position: relative;
    display: block;
    width: 100%;
    height: 100%;
    overflow: hidden;
    background: var(--panel);
  }

  img {
    position: absolute;
    max-width: none;
  }
</style>
