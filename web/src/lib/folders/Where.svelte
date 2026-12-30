<!-- A walk through the folders of the gallery, to say where something goes. The folder that is open is the chosen one. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { t } from '../text';
  import Walk from '../ui/Walk.svelte';
  import { createFolder, folderOf, type Folder } from './api';
  import { folderProblem } from './doing.svelte';
  import NameField from '../ui/NameField.svelte';

  let { start, without, folder = $bindable() }: {
    /** The folder to begin with. If there is no other in it, its neighbours are shown. */
    start: string;
    /** This one is not in the list, because nothing can go into itself. */
    without?: string;
    folder?: Folder;
  } = $props();

  let busy = $state(false);
  let failed = $state(false);
  let asked = '';
  let latest = 0;

  /** The name of a new folder while somebody writes it */
  let name = $state<string>();
  let refused = $state('');

  const step = ({ id, name }: { id: string; name: string }) => ({ key: id, name });
  const folders = $derived(folder?.folders.filter(({ id }) => id !== without) ?? []);

  $effect(() => {
    const first = start;
    untrack(() => void open(first, true));
  });

  async function open(id: string, first = false) {
    const turn = ++latest;
    asked = id;
    busy = true;
    failed = false;
    name = undefined;
    try {
      let found = await folderOf(id);
      const above = found.path.at(-1);
      if (first && above && !found.folders.length) found = await folderOf(above.id);
      if (turn === latest) folder = found;
    } catch {
      if (turn === latest) failed = true;
    } finally {
      if (turn === latest) busy = false;
    }
  }

  async function make(event: SubmitEvent) {
    event.preventDefault();
    if (busy || !folder || !name) return;
    busy = true;
    refused = '';
    // Somebody can open another folder until this one is there. Then they stay in that.
    const turn = latest;
    try {
      const made = await createFolder(folder.id, name.trim());
      if (turn === latest) await open(made.folder);
    } catch (error) {
      if (turn !== latest) return;
      refused = folderProblem(error);
      busy = false;
    }
  }
</script>

<Walk
  way={folder ? [...folder.path, folder].map(step) : []} here={folder?.id} folders={folders.map(step)} {busy}
  problem={failed ? t.common.loadProblem : undefined} note={folder && !folders.length && !busy ? t.picker.none : undefined}
  onopen={open} onagain={() => open(asked)}
/>
{#if folder?.may_change}
  {#if name === undefined}
    <button class="text-action" type="button" onclick={() => { name = ''; refused = ''; }}>{t.files.newFolder}</button>
  {:else}
    <form onsubmit={make}>
      <NameField bind:name={() => name ?? '', (typed) => (name = typed)} label={t.files.newFolderIn(folder.name)} problem={refused} />
      <div class="actions">
        <button class="secondary-action" disabled={busy || !name.trim()}>{t.files.create}</button>
        <button class="quiet-action" type="button" onclick={() => (name = undefined)}>{t.common.cancel}</button>
      </div>
    </form>
  {/if}
{/if}

<style>
  form {
    display: grid;
    gap: 12px;
  }

  .text-action {
    justify-self: start;
  }
</style>
