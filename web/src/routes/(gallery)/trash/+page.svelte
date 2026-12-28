<script lang="ts">
  import Moves from '#lib/photos/Moves.svelte';
  import Photos from '#lib/photos/Photos.svelte';
  import { questionIn } from '#lib/photos/question.ts';
  import { session } from '#lib/session.svelte.ts';
  import { t } from '#lib/text/index.ts';

  const help = $derived([t.photos.trashHelp, ...(session.config?.nextcloud_linking_enabled ? [t.photos.trashNextcloud] : [])].join(' '));
</script>

<Photos
  question={questionIn('?trash')} within="?trash" title={t.pages.trash}
  none={t.photos.noTrash} noneHelp={t.photos.noTrashHelp} {help}
>
  {#snippet above()}<Moves />{/snippet}
</Photos>
