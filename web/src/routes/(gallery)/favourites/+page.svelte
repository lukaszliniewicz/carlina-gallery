<script lang="ts">
  import Photos from '#lib/photos/Photos.svelte';
  import { t } from '#lib/text/index.ts';
</script>

<Photos
  question={{ selection: { favourite: 'mine' } }} title={t.pages.favourites}
  none={t.photos.noFavourites} noneHelp={t.photos.noFavouritesHelp}
/>
