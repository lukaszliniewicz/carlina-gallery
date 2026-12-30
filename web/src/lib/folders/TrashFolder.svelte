<!-- Says what goes to the trash with a folder, and asks whether it shall. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { contentsIn, contentsOf, trashFolder, type Contents, type Folder } from './api';
  import { changing, folderProblem } from './doing.svelte';

  let { folder, onclose }: { folder: Folder; onclose: () => void } = $props();

  const changes = changing(() => onclose());
  let contents = $state.raw<Contents>();
  let problem = $state('');
  let busy = $state(false);

  onMount(() => {
    contentsOf(folder.id).then((found) => (contents = found), (error: unknown) => (problem = folderProblem(error)));
  });

  async function trash() {
    if (busy || !contents) return;
    busy = true;
    problem = '';
    const { id, name, path } = folder;
    try {
      const { change } = await trashFolder(id, contents);
      await changes.done(t.files.trashed(name), change, path.at(-1)!.id, id);
    } catch (error) {
      const now = contentsIn(error);
      if (now) contents = now;
      problem = now ? t.files.otherContents : changes.problem(error);
      busy = false;
    }
  }
</script>

<Dialog title={t.files.trashTitle(folder.name)} {onclose}>
  <div class="content">
    {#if contents}
      <p>{t.files.trashHelp(contents.photos, contents.folders)}</p>
      {#if contents.other_files}<p>{t.files.trashOthers(contents.other_files)}</p>{/if}
    {:else if !problem}<p role="status">{t.files.looking}</p>{/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    <div class="actions">
      <button class="danger-action" type="button" disabled={busy || !contents} onclick={trash}>{t.actions.trashLong}</button>
      <button class="quiet-action" type="button" onclick={onclose}>{t.common.cancel}</button>
    </div>
  </div>
</Dialog>

<style>
  .content {
    display: grid;
    padding: 0;
    gap: 14px;
  }
</style>
