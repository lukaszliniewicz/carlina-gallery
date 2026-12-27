<!-- The new timeline. It moves to / as soon as it can do all that the old page can. -->
<script lang="ts">
  import { page } from '$app/state';
  import Collect from '#lib/albums/Collect.svelte';
  import Photos from '#lib/photos/Photos.svelte';

  const album = $derived(page.url.searchParams.get('for'));
</script>

{#if album}{#key album}<Collect id={album} />{/key}{:else}<Photos />{/if}
