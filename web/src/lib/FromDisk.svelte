<!-- For a folder in Nextcloud whose files are on a disk of this server: the gallery reads them there, and changes them through Nextcloud or on the disk. -->
<script lang="ts">
  import { APIError } from './auth';
  import FolderPicker from './FolderPicker.svelte';
  import { changeOver, compareWithDisk, forgetDiskCopy, useDiskCopy, type Comparison, type LocalSourceRoot, type NextcloudDAVSource } from './sources';
  import { t } from './text';
  import Dialog from './ui/Dialog.svelte';

  let { source, name, roots, csrfToken, onchanged, onchangedover }: {
    source: NextcloudDAVSource;
    name: string;
    roots: LocalSourceRoot[];
    csrfToken: string;
    onchanged: () => void;
    /** It is a folder of the server now. */
    onchangedover: () => void;
  } = $props();

  const id = $props.id();
  let asking = $state(false);
  let wanted = $state('');
  let path = $state('');
  let busy = $state(false);
  let problem = $state('');
  /** What came of comparing with a folder. Only then does the gallery ask whether it should read that one. */
  let compared = $state.raw<Comparison & { root: string; path: string }>();
  /** The gallery also changes the files on the disk. Only their own person can decide that. */
  let without = $state(false);
  let copy = $derived(source.disk_copy);

  const root = $derived(roots.find((one) => one.id === wanted) ?? roots[0]);
  const place = $derived(path === '/' ? root.label : path.slice(path.lastIndexOf('/') + 1));

  function ask() {
    problem = '';
    compared = undefined;
    without = false;
    asking = true;
  }

  async function run(action: () => Promise<void>) {
    busy = true;
    problem = '';
    try {
      await action();
    } catch (error) {
      problem = (error instanceof APIError && t.fromDisk.problems[error.code]) || t.fromDisk.problem;
    } finally {
      busy = false;
    }
  }

  const compare = () => run(async () => {
    const folder = { root: root.id, path };
    const found = await compareWithDisk(source.id, folder.root, folder.path, csrfToken);
    if (!asking) return;
    // The server refuses a folder with more than one other file in a hundred.
    if ((found.missing + found.different) * 100 > found.looked_at) problem = t.fromDisk.problems.not_the_same;
    else compared = { ...found, ...folder };
  });

  const take = () => run(async () => {
    const { root, path } = compared!;
    if (without) {
      await changeOver(source.id, root, path, csrfToken);
      onchangedover();
    } else {
      copy = (await useDiskCopy(source.id, root, path, csrfToken)).disk_copy;
      asking = false;
      onchanged();
    }
  });

  const forget = () => run(async () => {
    copy = (await forgetDiskCopy(source.id, csrfToken)).disk_copy;
    onchanged();
  });
</script>

<section aria-labelledby={id}>
  <h3 {id}>{copy ? t.fromDisk.on : t.fromDisk.title}</h3>
  <p>{copy ? t.fromDisk.onHelp(copy.root_label, copy.path) : t.fromDisk.help}</p>
  {#if problem && !asking}<p class="form-message error" role="alert">{problem}</p>{/if}
  <div class="actions">
    {#if roots.length}<button class="secondary-action" type="button" disabled={busy} onclick={ask}>{copy ? t.fromDisk.change : t.fromDisk.choose}</button>{/if}
    {#if copy}<button class="quiet-action" type="button" disabled={busy} onclick={forget}>{t.fromDisk.stop}</button>{/if}
  </div>
</section>

{#if asking}
  <Dialog title={compared ? t.fromDisk.sure(name) : t.fromDisk.question(name)} onclose={() => (asking = false)}>
    <!-- The chosen folder stays open behind the question. -->
    <fieldset class="folder" disabled={busy} hidden={!!compared}>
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
    </fieldset>
    {#if compared}
      {@const others = compared.missing + compared.different}
      <p>{others ? t.fromDisk.mostly(compared.looked_at, others) : t.fromDisk.same(compared.looked_at)}</p>
      {#if source.yours}
        <div class="ways" role="radiogroup" aria-labelledby={`${id}-ways`}>
          <h3 id={`${id}-ways`}>{t.fromDisk.ways}</h3>
          <label class="choice">
            <input type="radio" name={`${id}-way`} value={false} bind:group={without} />
            <span><strong>{t.fromDisk.through}</strong><small>{t.fromDisk.throughHelp}</small></span>
          </label>
          <label class="choice">
            <input type="radio" name={`${id}-way`} value={true} bind:group={without} />
            <span><strong>{t.fromDisk.without}</strong><small>{t.fromDisk.withoutHelp}</small></span>
          </label>
        </div>
        {#if without}
          <ul>
            {#each t.fromDisk.means as line (line)}<li>{line}</li>{/each}
          </ul>
        {/if}
      {:else}
        <p>{t.fromDisk.throughHelp}</p>
      {/if}
    {/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    <div class="actions">
      {#if compared}
        <button class="primary-action" type="button" disabled={busy} onclick={take}>{busy ? t.fromDisk.changing : t.fromDisk.take}</button>
      {:else}
        <button class="primary-action" type="button" disabled={!path || busy} onclick={compare}>{busy ? t.fromDisk.comparing : t.fromDisk.compare(place)}</button>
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

  .folder {
    min-width: 0;
  }

  .folder:not([hidden]),
  .ways {
    display: grid;
    gap: 14px;
  }

  .ways {
    margin-top: 18px;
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
