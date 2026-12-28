<script lang="ts">
  import Photos from '#lib/photos/Photos.svelte';
  import { questionIn } from '#lib/photos/question.ts';
  import { t } from '#lib/text/index.ts';
</script>

<Photos
  question={questionIn('?favourites')} within="?favourites" title={t.pages.favourites}
  none={t.photos.noFavourites} noneHelp={t.photos.noFavouritesHelp}
/>
