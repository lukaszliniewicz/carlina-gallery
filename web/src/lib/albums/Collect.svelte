<!-- All photos, to choose some of them for an album. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import Back from '../frame/Back.svelte';
  import Photos from '../photos/Photos.svelte';
  import { questionIn } from '../photos/question';
  import { t } from '../text';
  import { albumOf, type Album } from './api';

  let { id, within }: { id: string; /** Labels that say which photos are wanted */ within: string } = $props();

  const wanted = $derived(questionIn(within));

  let album = $state.raw<Album>();

  $effect(() => {
    const under = new AbortController();
    albumOf(id, under.signal).then((found) => (album = found), () => void (under.signal.aborted || goto('/albums')));
    return () => under.abort();
  });
</script>

{#if album}
  {@const name = album.name}
  <!-- An album has photos of its own library only. -->
  <Photos
    collect={album} title={t.albums.choose(name)} {within} search help={t.albums.chooseHelp}
    question={{ ...wanted, selection: wanted.selection ? { all: [{ library: album.library }, wanted.selection] } : { library: album.library } }}
  >
    {#snippet before()}<Back href="/albums/{id}" label={t.albums.backTo(name)} />{/snippet}
  </Photos>
{/if}
