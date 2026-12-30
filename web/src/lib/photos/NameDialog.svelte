<!-- Asks for another name of the file of one photo. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import NameField from '../ui/NameField.svelte';
  import { act } from './actions';
  import type { Asked } from './Asking.svelte';
  import { endingOf } from './changes';

  let { list, target, photos, onclose }: Asked = $props();

  const file = untrack(() => photos[0].name);
  const ending = endingOf(file);
  const old = file.slice(0, file.length - ending.length);
  let name = $state(old);
  let busy = $state(false);
  const wanted = $derived(name.trim());

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (busy) return;
    busy = true;
    const chosen = wanted; // Somebody can go on writing meanwhile.
    if (await act(list, target, [{ rename: { name: chosen } }], () => t.done.rename(chosen + ending))) onclose(true);
    busy = false;
  }
</script>

<Dialog title={t.files.renameTitle(file)} onclose={() => onclose(false)}>
  <form onsubmit={save}>
    <NameField bind:name label={t.files.name} {ending} />
    <p>{t.files.belongs}</p>
    <div class="actions">
      <button class="primary-action" disabled={busy || !wanted || wanted === old}>{t.files.rename}</button>
      <button class="quiet-action" type="button" onclick={() => onclose(false)}>{t.common.cancel}</button>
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
