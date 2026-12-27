<!-- All photos, to choose some of them for an album. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import Back from '../frame/Back.svelte';
  import Photos from '../photos/Photos.svelte';
  import { t } from '../text';
  import { albumOf, type Album } from './api';

  let { id }: { id: string } = $props();

  let album = $state.raw<Album>();

  $effect(() => {
    const under = new AbortController();
    albumOf(id, under.signal).then((found) => (album = found), () => void (under.signal.aborted || goto('/albums')));
    return () => under.abort();
  });
</script>

{#if album}
  {@const name = album.name}
  <Photos collect={album} title={t.albums.choose(name)}>
    {#snippet before()}<Back href="/albums/{id}" label={t.albums.backTo(name)} />{/snippet}
  </Photos>
{/if}
