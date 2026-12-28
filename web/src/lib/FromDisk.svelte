<!-- For a folder in Nextcloud whose files are on a disk of this server: from now on, the gallery reads them there. -->
<script lang="ts">
  import { APIError } from './auth';
  import FolderPicker from './FolderPicker.svelte';
  import { changeOver, type Comparison, type LocalSourceRoot, type SourceBinding } from './sources';
  import { t } from './text';
  import Dialog from './ui/Dialog.svelte';

  let { source, name, roots, csrfToken, ondone }: {
    source: SourceBinding;
    name: string;
    roots: LocalSourceRoot[];
    csrfToken: string;
    ondone: () => void;
  } = $props();

  const id = $props.id();
  let asking = $state(false);
  let wanted = $state('');
  let path = $state('');
  let busy = $state(false);
  let problem = $state('');
  /** What came of comparing. Only then does the gallery ask whether it should do it. */
  let compared = $state.raw<Comparison>();

  const root = $derived(roots.find((one) => one.id === wanted) ?? roots[0]);
  const place = $derived(path === '/' ? root.label : path.slice(path.lastIndexOf('/') + 1));

  function ask() {
    problem = '';
    compared = undefined;
    asking = true;
  }

  async function run(onlyLook: boolean) {
    busy = true;
    problem = '';
    try {
      const found = await changeOver(source.id, root.id, path, onlyLook, csrfToken);
      if (onlyLook) compared = found;
      else ondone();
    } catch (error) {
      problem = (error instanceof APIError && t.fromDisk.problems[error.code]) || t.fromDisk.problem;
    } finally {
      busy = false;
    }
  }
</script>

<section aria-labelledby={id}>
  <h3 {id}>{t.fromDisk.title}</h3>
  <p>{t.fromDisk.help}</p>
  <div class="actions"><button class="secondary-action" type="button" onclick={ask}>{t.fromDisk.choose}</button></div>
</section>

{#if asking}
  <Dialog title={compared ? t.fromDisk.sure(name) : t.fromDisk.question(name)} onclose={() => (asking = false)}>
    <!-- The chosen folder stays open behind the question. -->
    <div class="folder" hidden={!!compared}>
      <p>{t.fromDisk.whereHelp}</p>
      {#if roots.length > 1}
        <div class="field">
          <label for={`${id}-root`}>{t.fromDisk.where}</label>
          <select id={`${id}-root`} value={root.id} onchange={(event) => (wanted = event.currentTarget.value)}>
            {#each roots as one (one.id)}<option value={one.id}>{one.label}</option>{/each}
          </select>
        </div>
      {/if}
      <FolderPicker origin={{ server: root.id }} {csrfToken} bind:path />
    </div>
    {#if compared}
      {@const others = compared.missing + compared.different}
      <p>{others ? t.fromDisk.mostly(compared.looked_at, others) : t.fromDisk.same(compared.looked_at)}</p>
      <ul>
        {#each t.fromDisk.means as line (line)}<li>{line}</li>{/each}
      </ul>
    {/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    <div class="actions">
      {#if compared}
        <button class="primary-action" type="button" disabled={busy} onclick={() => run(false)}>{busy ? t.fromDisk.changing : t.fromDisk.take}</button>
      {:else}
        <button class="primary-action" type="button" disabled={!path || busy} onclick={() => run(true)}>{busy ? t.fromDisk.comparing : t.fromDisk.compare(place)}</button>
      {/if}
      <button class="secondary-action" type="button" onclick={() => (asking = false)}>{t.common.cancel}</button>
    </div>
  </Dialog>
{/if}

<style>
  section {
    display: grid;
    padding: 14px 0 12px;
    gap: 8px;
  }

  .folder:not([hidden]) {
    display: grid;
    gap: 14px;
  }

  ul {
    display: grid;
    margin: 14px 0 0;
    padding-left: 20px;
    gap: 8px;
    list-style: disc;
  }

  h3 {
    font-size: 16px;
  }
</style>
