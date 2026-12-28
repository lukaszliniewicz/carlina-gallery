<!-- A part of a photo, cut out of its preview. It fills the square around it. -->
<script lang="ts">
  import type { Photo } from '../photos/api';
  import { pictureChoices, previewStore, previewURL } from '../previews.svelte';
  import { previewed } from '../ui/picture';
  import type { Area } from './api';

  let { photo, area }: { photo: Photo; area: Area } = $props();

  const picture = $derived(pictureChoices(previewStore.of(previewed(photo)), 'viewer').at(-1));
</script>

<span>
  {#if picture}
    <img
      src={previewURL(picture)} alt="" draggable="false"
      style:width="{100 / area.width}%" style:left="{(-100 * area.x) / area.width}%" style:top="{(-100 * area.y) / area.height}%"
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
    height: auto;
  }
</style>
