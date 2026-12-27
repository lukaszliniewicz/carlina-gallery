<!-- A picture of a photo in a list. If there is none yet, the server is asked for it while this is on the page. -->
<script lang="ts">
  import type { Photo } from '../photos/api';
  import { pictureChoices, previewStore, previewURL } from '../previews.svelte';

  let { photo, width, alt }: {
    photo: Photo;
    /** How wide it is on the page, for the choice of a file. */
    width: number;
    alt: string;
  } = $props();

  const previewed = $derived({ asset_id: photo.id, revision_id: photo.version, previews: photo.previews });
  const previews = $derived(previewStore.of(previewed));
  const choices = $derived(pictureChoices(previews, 'card'));
  const waits = $derived(!choices.length && !previews.failed);

  $effect(() => {
    if (waits) return previewStore.want(previewed, 'card');
  });

  function broken({ currentTarget }: Event) {
    const address = (currentTarget as HTMLImageElement).currentSrc;
    const preview = choices.find((choice) => address.endsWith(previewURL(choice)));
    if (preview) previewStore.broken(previewed, preview);
  }
</script>

{#if choices.length}
  <img
    sizes="{Math.round(width)}px" srcset={choices.map((choice) => `${previewURL(choice)} ${choice.width}w`).join(', ')}
    src={previewURL(choices[0])} {alt} decoding="async" draggable="false" onerror={broken}
  />
{:else}
  <span role="img" aria-label={alt} class={{ waits }}>{waits ? '' : photo.name}</span>
{/if}

<style>
  img,
  span {
    display: block;
    width: 100%;
    height: 100%;
  }

  img {
    color: transparent;
    object-fit: cover;
  }

  span {
    display: grid;
    padding: 10px;
    place-content: center;
    overflow: hidden;
    color: var(--quiet);
    font-size: 15px;
    text-align: center;
    overflow-wrap: anywhere;
  }
</style>
