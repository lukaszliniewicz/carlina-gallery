<!-- A walk through the folders of an account or of the server. The folder that is open is the chosen one. -->
<script lang="ts">
  import { tick, untrack } from 'svelte';
  import { APIError } from './auth';
  import { listFolders, type FolderList, type FolderOrigin } from './sources';
  import Icon from './ui/Icon.svelte';

  let { origin, start = '/', csrfToken, path = $bindable('') }: {
    origin: FolderOrigin;
    /** Where to begin, if there is such a folder. */
    start?: string;
    csrfToken: string;
    /** The chosen folder. Empty while it is not certain that there is one. */
    path?: string;
  } = $props();

  let folders = $state.raw<FolderList['directories']>([]);
  let next = $state('');
  let busy = $state(false);
  let problem = $state('');
  /** The folder has too many others in it for a list. */
  let tooMany = $state(false);
  let asked = $state('');
  let latest = 0;

  const key = $derived(JSON.stringify(origin));
  const steps = $derived(
    path.split('/').filter(Boolean).map((name, index, names) => ({ name, path: `/${names.slice(0, index + 1).join('/')}` }))
  );

  $effect(() => {
    void key;
    const first = start;
    untrack(() => {
      path = '';
      folders = [];
      next = '';
      void open(first);
    });
  });

  async function open(wanted: string) {
    const turn = ++latest;
    asked = wanted;
    busy = true;
    problem = '';
    tooMany = false;
    try {
      const list = await listFolders(origin, { path: wanted }, csrfToken);
      if (turn !== latest) return;
      path = list.path;
      folders = list.directories;
      next = list.next_cursor ?? '';
    } catch (error) {
      if (turn !== latest) return;
      const status = error instanceof APIError ? error.status : 0;
      if (wanted !== '/' && wanted === start && !path && status === 404) return void open('/');
      if (status === 413) {
        path = wanted;
        folders = [];
        next = '';
        tooMany = true;
      } else problem = explain(status);
    } finally {
      if (turn === latest) busy = false;
    }
  }

  /** The button of the folder is gone, so the keyboard goes on from the name of the folder. */
  async function enter(event: MouseEvent & { currentTarget: HTMLElement }, wanted: string) {
    const picker = event.currentTarget.closest('.picker');
    await open(wanted);
    await tick();
    if (document.activeElement === document.body) picker?.querySelector<HTMLElement>('[aria-current]')?.focus();
  }

  async function more() {
    const turn = ++latest;
    busy = true;
    try {
      const list = await listFolders(origin, { cursor: next }, csrfToken);
      if (turn !== latest) return;
      folders = [...folders, ...list.directories];
      next = list.next_cursor ?? '';
    } catch {
      // The place in the list was forgotten in the meantime, so it starts from the top again.
      if (turn === latest) void open(path);
    } finally {
      if (turn === latest) busy = false;
    }
  }

  function explain(status: number) {
    if (status === 403) return 'You may not look into this folder.';
    if (status === 404) return 'This folder is not there any more.';
    if (status === 503) return 'The folders cannot be reached at the moment.';
    return 'The folders could not be loaded.';
  }
</script>

<div class="picker" role="group" aria-label="Folder" aria-busy={busy}>
  <nav aria-label="Folders above">
    <button type="button" onclick={() => open('/')} aria-current={path === '/' ? 'location' : undefined}>All folders</button>
    {#each steps as step (step.path)}
      <Icon name="right" />
      <button type="button" onclick={() => open(step.path)} aria-current={path === step.path ? 'location' : undefined}>{step.name}</button>
    {/each}
  </nav>
  {#if problem}
    <p role="alert">{problem} <button class="text-action" type="button" onclick={() => open(asked)}>Try again</button></p>
  {:else if tooMany}
    <p>There are too many folders in it for a list. You can add the whole folder.</p>
  {:else if path && folders.length === 0 && !busy}
    <p>There are no other folders in it.</p>
  {/if}
  <ul>
    {#each folders as folder (folder.path)}
      <li><button type="button" onclick={(event) => enter(event, folder.path)}><Icon name="folder" />{folder.name}</button></li>
    {/each}
    {#if next}<li><button type="button" disabled={busy} onclick={more}>Show more folders</button></li>{/if}
  </ul>
</div>

<style>
  .picker {
    border: 1px solid var(--edge);
    border-radius: 10px;
    background: var(--ground);
  }

  [aria-busy='true'] ul {
    opacity: 0.5;
  }

  nav {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    padding: 4px;
    border-bottom: 1px solid var(--line);
  }

  nav :global(svg) {
    width: 16px;
    color: var(--quiet);
  }

  button:not(.text-action) {
    display: flex;
    align-items: center;
    min-height: 44px;
    padding: 0 10px;
    gap: 10px;
    border-radius: 8px;
    text-align: start;
    overflow-wrap: anywhere;
  }

  button:not(.text-action):hover {
    background: var(--panel);
  }

  [aria-current] {
    font-weight: 600;
  }

  p {
    padding: 12px 14px;
    color: var(--quiet);
  }

  ul {
    height: 264px;
    margin: 0;
    padding: 4px;
    overflow-y: auto;
    list-style: none;
  }

  li button {
    width: 100%;
  }
</style>
