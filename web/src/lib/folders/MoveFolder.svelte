<!-- Asks where a folder goes, with everything in it. -->
<script lang="ts">
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { changeFolder, type Folder } from './api';
  import { changing } from './doing.svelte';
  import Where from './Where.svelte';

  let { folder, onclose }: {
    /** Not a chosen one, so there is another above it. */
    folder: Folder;
    onclose: () => void;
  } = $props();

  const change = changing(() => onclose());
  let to = $state.raw<Folder>();
  let problem = $state('');
  let busy = $state(false);
  const above = $derived(folder.path.at(-1)!.id);

  async function move() {
    if (busy || !to) return;
    busy = true;
    problem = '';
    const { id } = folder;
    const words = t.files.movedFolder(folder.name, to.name);
    try {
      const moved = await changeFolder(id, { in: to.id });
      await change.done(words, moved.change, moved.folder, id);
    } catch (error) {
      problem = change.problem(error);
      busy = false;
    }
  }
</script>

<Dialog title={t.files.moveTitle(folder.name)} {onclose}>
  <div class="content">
    <Where start={above} without={folder.id} bind:folder={to} />
    <p class="help">{t.files.onDisk}</p>
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    <div class="actions">
      <button class="primary-action" type="button" disabled={busy || !to?.may_change || to.id === above} onclick={move}>{to ? t.files.moveTo(to.name) : t.files.move}</button>
      <button class="quiet-action" type="button" onclick={onclose}>{t.common.cancel}</button>
    </div>
  </div>
</Dialog>

<style>
  .content {
    display: grid;
    padding: 0;
    gap: 16px;
  }

  .help {
    color: var(--quiet);
  }
</style>
