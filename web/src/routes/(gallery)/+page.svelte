<!-- All photos, or those that fit a search. -->
<script lang="ts">
  import { page } from '$app/state';
  import Collect from '#lib/albums/Collect.svelte';
  import Photos from '#lib/photos/Photos.svelte';
  import { questionIn } from '#lib/photos/question.ts';
  import { addressOf, conditionsIn } from '#lib/search/labels.ts';
  import UploadButton from '#lib/uploads/UploadButton.svelte';

  const album = $derived(page.url.searchParams.get('for'));
  const within = $derived(addressOf('', conditionsIn(page.url.search)));
</script>

{#snippet end()}{#if !within}<UploadButton />{/if}{/snippet}
{#if album}{#key `${album} ${within}`}<Collect id={album} {within} />{/key}
{:else}{#key within}<Photos question={questionIn(within)} {within} search {end} />{/key}{/if}
