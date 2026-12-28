<!-- Up to three photos of an album: one large, two small ones beside it. -->
<script lang="ts">
  import type { Photo } from '../photos/api';
  import Icon from '../ui/Icon.svelte';
  import Picture from '../ui/Picture.svelte';

  let { photos }: { photos: Photo[] } = $props();
</script>

<span class={['cover', { one: photos.length < 3 }]}>
  {#each photos.length < 3 ? photos.slice(0, 1) : photos as photo, index (photo.id)}
    <span><Picture {photo} width={index ? 90 : photos.length < 3 ? 280 : 190} alt="" /></span>
  {:else}<Icon name="album" />{/each}
</span>

<style>
  .cover {
    display: grid;
    grid-template: repeat(2, minmax(0, 1fr)) / minmax(0, 2fr) minmax(0, 1fr);
    overflow: hidden;
    aspect-ratio: 4 / 3;
    gap: 3px;
    border-radius: 8px;
    color: var(--quiet);
    place-items: center;
  }

  .one {
    grid-template: minmax(0, 1fr) / minmax(0, 1fr);
    background: var(--panel);
  }

  .cover > span {
    width: 100%;
    height: 100%;
    background: var(--panel);
  }

  .cover:not(.one) > span:first-child {
    grid-row: span 2;
  }
</style>
