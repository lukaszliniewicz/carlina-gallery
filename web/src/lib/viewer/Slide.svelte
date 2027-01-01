<!-- One photo on the stage: what is there at once, then the large preview, then the original when it is enlarged. -->
<script lang="ts">
  import type { Photo } from '../photos/api';
  import { fit, type Box, type Room } from '../photos/zoom';
  import { pictureChoices, previewStore, previewURL } from '../previews.svelte';
  import { t } from '../text';
  import { previewed, reportBroken, sourceSet } from '../ui/picture';
  import Original from './Original.svelte';

  let { photo, alt, box, room, near = false }: {
    photo: Photo;
    alt: string;
    /** Where an enlarged photo lies. Without it the whole photo is shown. */
    box?: Box;
    room: Room;
    /** Not on the screen yet, but probably next. */
    near?: boolean;
  } = $props();

  const known = $derived(previewed(photo));
  const previews = $derived(previewStore.of(known));
  const first = $derived(pictureChoices(previews, 'card')[0]);
  const choices = $derived(pictureChoices(previews, 'viewer'));
  const whole = $derived(fit(photo, room));
  const place = $derived(box ?? whole);
  const widest = $derived(choices.at(-1)?.width ?? 0);
  // Loading begins with the first step towards the photo, and what is there stays until somebody goes on.
  const closer = $derived(!near && box && box.width > whole.width && (previews.large || previews.failed) && photo.width > widest);
  let opened = $state.raw<string>();
  $effect(() => {
    if (closer) opened = photo.id;
  });

  $effect(() => previewStore.want(known, near ? 'next' : 'viewer'));
</script>

<div style:left="{place.left}px" style:top="{place.top}px" style:width="{place.width}px" style:height="{place.height}px">
  {#if first}
    <img src={previewURL(first)} alt="" draggable="false" />
    <img
      sizes="{Math.round(place.width)}px" srcset={sourceSet(choices)} src={previewURL(choices.at(-1)!)} {alt} draggable="false"
      onerror={(event) => reportBroken(known, choices, event)}
    />
  {:else}
    <p>{previews.failed ? t.photo.failed : t.photo.preparing}</p>
  {/if}
  {#if !near && opened === photo.id}<Original {photo} needed={place.width * window.devicePixelRatio > widest * 1.1} />{/if}
</div>

<style>
  div {
    position: absolute;
  }

  img {
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    color: transparent;
  }

  p {
    display: grid;
    height: 100%;
    padding: 20px;
    color: var(--quiet);
    text-align: center;
    place-content: center;
  }
</style>
