<script lang="ts">
  import { page } from '$app/state';
  import Photos from '#lib/photos/Photos.svelte';
  import { questionIn } from '#lib/photos/question.ts';
  import { conditionsIn } from '#lib/search/labels.ts';
  import { t } from '#lib/text/index.ts';

  const within = $derived(`?${new URLSearchParams([['favourites', ''], ...conditionsIn(page.url.search)])}`);
</script>

{#key within}
  <Photos question={questionIn(within)} {within} search title={t.pages.favourites} none={t.photos.noFavourites} noneHelp={t.photos.noFavouritesHelp} />
{/key}
