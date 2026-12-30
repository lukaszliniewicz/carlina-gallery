<!-- Asks for the name of a new folder, or for another name. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { changeFolder, createFolder, type Folder } from './api';
  import { changing } from './doing.svelte';
  import NameField from '../ui/NameField.svelte';

  let { folder, renames, onclose }: {
    folder: Folder;
    /** Otherwise a new folder is made in this one. */
    renames: boolean;
    onclose: () => void;
  } = $props();

  const change = changing(() => onclose());
  let name = $state(untrack(() => (renames ? folder.name : '')));
  let problem = $state('');
  let busy = $state(false);
  const wanted = $derived(name.trim());

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (busy) return;
    busy = true;
    problem = '';
    const { id, name: old } = folder;
    // The page forgets what it has asked as soon as this is closed.
    const words = renames ? t.files.renamed(old, wanted) : t.files.created(wanted);
    try {
      const made = renames ? await changeFolder(id, { name: wanted }) : await createFolder(id, wanted);
      await change.done(words, made.change, made.folder, id);
    } catch (error) {
      problem = change.problem(error);
      busy = false;
    }
  }
</script>

<Dialog title={renames ? t.files.renameTitle(folder.name) : t.files.newFolderIn(folder.name)} {onclose}>
  <form onsubmit={save}>
    <NameField bind:name label={t.files.name} {problem} />
    {#if renames}<p>{t.files.onDisk}</p>{/if}
    <div class="actions">
      <button class="primary-action" disabled={busy || !wanted || (renames && wanted === folder.name)}>{renames ? t.files.rename : t.files.create}</button>
      <button class="quiet-action" type="button" onclick={onclose}>{t.common.cancel}</button>
    </div>
  </form>
</Dialog>

<style>
  form {
    display: grid;
    gap: 16px;
  }

  p {
    color: var(--quiet);
  }
</style>
