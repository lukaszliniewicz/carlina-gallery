<script lang="ts">
  import Photos from '#lib/photos/Photos.svelte';
  import { questionIn } from '#lib/photos/question.ts';
  import { t } from '#lib/text/index.ts';
</script>

<Photos
  question={questionIn('?trash')} within="?trash" title={t.pages.trash}
  none={t.photos.noTrash} noneHelp={t.photos.noTrashHelp} help={t.photos.trashHelp}
/>
