<!-- The new timeline. It moves to / as soon as it can do all that the old page can. -->
<script lang="ts">
  import { page } from '$app/state';
  import Collect from '#lib/albums/Collect.svelte';
  import Photos from '#lib/photos/Photos.svelte';
  import { questionIn } from '#lib/photos/question.ts';
  import { addressOf, conditionsIn } from '#lib/search/labels.ts';

  const album = $derived(page.url.searchParams.get('for'));
  const within = $derived(addressOf('', conditionsIn(page.url.search)));
</script>

{#if album}{#key album}<Collect id={album} />{/key}
{:else}{#key within}<Photos question={questionIn(within)} {within} search />{/key}{/if}
