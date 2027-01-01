<!--
  Every pixel of an enlarged photo, laid over its preview: the original itself, or a picture in full size that the server
  makes if the browser cannot show that or may not have it.
-->
<script lang="ts">
  import { originalOf } from '../photos/actions';
  import type { Photo } from '../photos/api';
  import { previewStore, previewURL } from '../previews.svelte';
  import { t } from '../text';
  import { previewed } from '../ui/picture';

  let { photo, needed }: {
    photo: Photo;
    /** Somebody looks so closely that the preview has too few pixels. Before that, this only loads. */
    needed: boolean;
  } = $props();

  // If a name promises too much, the picture fails to load, and the server makes one.
  const shownByBrowsers = /\.(jpe?g|webp)$/i;
  // Each needs 4 bytes, and a browser on a phone gives up when that is too much. The server has the same limit.
  const mostPixels = 64_000_000;

  let refused = $state.raw<string>();
  let loaded = $state.raw<string>();
  const { version } = $derived(photo);
  const itself = $derived(shownByBrowsers.test(photo.name) && photo.width * photo.height <= mostPixels && refused !== version);
  const known = $derived(previewed(photo));
  const previews = $derived(previewStore.of(known));
  // The browser may show the same address from its memory, without asking for a newer file.
  const address = $derived(itself ? `${originalOf(photo.id)}?version=${version}` : previews.full && previewURL(previews.full));

  $effect(() => (itself ? undefined : previewStore.want(known, 'full')));

  function show({ currentTarget }: Event) {
    const { naturalWidth, naturalHeight } = currentTarget as HTMLImageElement;
    // The file may have been replaced since the page has heard of the photo.
    const other = Math.abs((naturalWidth * photo.height) / (naturalHeight * photo.width) - 1) > 0.01;
    if (itself && other) refused = version;
    else loaded = version;
  }

  function fail() {
    if (itself) refused = version;
    else if (previews.full) previewStore.broken(known, previews.full);
  }
</script>

{#if address}
  {#key `${version} ${address}`}
    <img src={address} alt="" decoding="async" draggable="false" onload={show} onerror={fail} />
  {/key}
{/if}
{#if needed && loaded !== version}
  <p role="status">{!itself && previews.failed ? t.photo.notSharper : t.photo.sharper}</p>
{/if}

<style>
  img {
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    color: transparent;
  }

  /* The slide is moved by a transformation, so this is fixed to the slide. */
  p {
    position: fixed;
    bottom: 16px;
    left: 50%;
    z-index: 1;
    padding: 6px 14px;
    border-radius: 8px;
    background: #0d0d0ecc;
    font-size: 15px;
    translate: -50% 0;
  }
</style>
