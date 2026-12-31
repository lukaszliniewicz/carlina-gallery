<!-- A folder of this server. The gallery sees only those that Compose gives it, so this also says how to do that. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import AddFolder from '../AddFolder.svelte';
  import type { AuthenticatedSession } from '../auth';
  import { listConfiguredLocalRoots, type LocalSourceRoot, type SourceBinding } from '../sources';
  import { t } from '../text';
  import Copy from '../ui/Copy.svelte';
  import Icon from '../ui/Icon.svelte';
  import { composeFile } from './compose-file';

  let { auth, onadded }: { auth: AuthenticatedSession; onadded: (source: SourceBinding) => void } = $props();

  const words = $derived(t.setup.server);
  const id = $props.id();
  const instructions = 'https://github.com/lukaszliniewicz/carlina-gallery/blob/main/docs/installation.md#add-your-photo-folders';

  let roots = $state.raw<LocalSourceRoot[]>();
  let folder = $state('');
  const path = $derived(folder.trim());

  // The gallery starts anew with another folder. It is away for a moment then, and the page is not.
  onMount(() => {
    let timer: ReturnType<typeof setTimeout> | undefined;
    let left = false;
    const look = async () => {
      if (document.visibilityState !== 'hidden') roots = await listConfiguredLocalRoots().then((answer) => answer.roots, () => roots);
      if (!left) timer = setTimeout(look, 4000);
    };
    void look();
    return () => {
      left = true;
      clearTimeout(timer);
    };
  });
</script>

{#snippet give()}
  <div class="give">
    <p>{words.explain}</p>
    <div class="field">
      <label for="{id}-folder">{words.folder}</label>
      <input id="{id}-folder" bind:value={folder} autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="/home/me/Pictures" aria-describedby="{id}-help" />
      <small id="{id}-help">{words.folderHelp}</small>
    </div>
    {#if path}
      <p>{words.file}</p>
      <Copy text={composeFile(path, roots?.map(({ label }) => label))} />
      <p>{words.run}</p>
      <Copy text="docker compose up --detach" />
      <p role="status">{words.waits}</p>
    {/if}
    <p class="more"><a href={instructions} target="_blank" rel="noreferrer">{words.instructions}</a></p>
  </div>
{/snippet}

{#if roots?.length}
  <AddFolder {auth} origins={roots.map((root) => ({ name: t.sources.onServer(root.label), where: { server: root.id } }))} {onadded} />
  <details>
    <summary><Icon name="right" />{words.another}</summary>
    {@render give()}
  </details>
{:else if roots}
  {@render give()}
{:else}
  <p role="status">{t.common.loading}</p>
{/if}

<style>
  .give {
    display: grid;
    gap: 16px;
  }

  .more {
    color: var(--quiet);
  }
</style>
