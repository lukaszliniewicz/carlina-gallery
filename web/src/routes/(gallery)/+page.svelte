<!-- All photos, or those that fit a search. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { page } from '$app/state';
  import Collect from '#lib/albums/Collect.svelte';
  import { Arrivals } from '#lib/arrivals/arrivals.svelte.ts';
  import Photos from '#lib/photos/Photos.svelte';
  import { questionIn } from '#lib/photos/question.ts';
  import { addressOf, conditionsIn, mannerIn } from '#lib/search/labels.ts';
  import UploadButton from '#lib/uploads/UploadButton.svelte';

  const album = $derived(page.url.searchParams.get('for'));
  const wanted = $derived(addressOf('', conditionsIn(page.url.search)));
  const within = $derived(addressOf('', conditionsIn(page.url.search), null, mannerIn(page.url.search)));

  const arrivals = new Arrivals();
  onMount(() => arrivals.follow());
</script>

{#snippet end()}{#if !within}<UploadButton />{/if}{/snippet}
{#if album}{#key `${album} ${wanted}`}<Collect id={album} {within} />{/key}
{:else}{#key wanted}<Photos question={questionIn(within)} {within} search {end} arrivals={within ? undefined : arrivals} />{/key}{/if}
