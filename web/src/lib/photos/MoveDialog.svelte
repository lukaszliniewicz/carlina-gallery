<!-- Asks into which folder the files of photos go. -->
<script lang="ts">
  import { onMount, untrack } from 'svelte';
  import { sourceFolders, type Folder } from '../folders/api';
  import Where from '../folders/Where.svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { act, type Target } from './actions';
  import { detailsOf } from './api';
  import type { Asked } from './Asking.svelte';

  let { list, target, count, photos, onclose }: Asked = $props();

  /** The folder that is open first. */
  let start = $state<string>();
  /** The folder of the first photo, once it is certain. */
  let current = $state<string>();
  let problem = $state(false);
  let to = $state.raw<Folder>();
  let number = $state(true);
  let busy = $state(false);

  /** The folder in which all of them are, if that is certain. */
  const from = $derived.by(() => {
    const { folder, subfolders } = list.question.selection ?? {};
    return typeof folder === 'string' && !subfolders ? folder : count === 1 ? current : undefined;
  });

  onMount(() => {
    const [first] = untrack(() => photos);
    const near = first ? detailsOf(first.id).then(({ file }) => file.folder?.id) : Promise.resolve(undefined);
    near.then(async (folder) => {
      current = folder;
      return (start = folder ?? (await sourceFolders()).find(({ may_receive }) => may_receive)?.id);
    }).then((found) => (problem = !found), () => (problem = true));
  });

  async function move() {
    if (busy || !to) return;
    busy = true;
    const { id, name, path } = to;
    // The viewer goes on to the next photo, which is not the one that comes back.
    const moved = target;
    const photos: Target = {
      which: () => moved.which(), meant: () => moved.meant(), leave: () => moved.leave?.(), back: () => moved.back?.(),
      above: path.map((folder) => folder.id)
    };
    if (await act(list, photos, [{ move: { to: id, number } }], (count, along) => t.done.move(count, name, along))) onclose(true);
    busy = false;
  }
</script>

<Dialog title={t.files.movePhotos(t.photos.count(count))} onclose={() => onclose(false)}>
  <div class="content">
    {#if start}<Where {start} bind:folder={to} />{/if}
    {#if problem}<p class="form-message error" role="alert">{t.common.loadProblem}</p>{/if}
    <label class="choice">
      <input type="checkbox" bind:checked={number} />
      <span><strong>{t.files.number}</strong><small>{t.files.numberHelp}</small></span>
    </label>
    <p>{t.files.belongs}</p>
    <div class="actions">
      <button class="primary-action" type="button" disabled={busy || !to?.may_receive || to.id === from} onclick={move}>{to ? t.files.moveTo(to.name) : t.files.move}</button>
      <button class="quiet-action" type="button" onclick={() => onclose(false)}>{t.common.cancel}</button>
    </div>
  </div>
</Dialog>

<style>
  .content {
    display: grid;
    padding: 0;
    gap: 16px;
  }

  p {
    color: var(--quiet);
  }
</style>
