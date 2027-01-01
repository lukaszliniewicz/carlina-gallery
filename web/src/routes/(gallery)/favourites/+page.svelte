<script lang="ts">
  import { page } from '$app/state';
  import Photos from '#lib/photos/Photos.svelte';
  import { questionIn } from '#lib/photos/question.ts';
  import { addressOf, conditionsIn, mannerIn } from '#lib/search/labels.ts';
  import { t } from '#lib/text/index.ts';

  const conditions = $derived(conditionsIn(page.url.search));
  const within = $derived(`?favourites=${addressOf('', conditions, null, mannerIn(page.url.search)).replace('?', '&')}`);
</script>

{#key String(conditions)}
  <Photos question={questionIn(within)} {within} search title={t.pages.favourites} none={t.photos.noFavourites} noneHelp={t.photos.noFavouritesHelp} />
{/key}
