<!-- The folders below a chosen one, each with a tick. A folder is only asked for when somebody opens the one it lies in. -->
<script lang="ts">
  import { SvelteMap } from 'svelte/reactivity';
  import { APIError } from './auth';
  import { choose, comesIn, hasName, isMixed, type Choice } from './folder-choice';
  import { listFolders, type FolderList, type FolderOrigin } from './sources';
  import { t } from './text';
  import Icon from './ui/Icon.svelte';

  let { origin, root, name, csrfToken, choice = $bindable(), within, disabled = false }: {
    origin: FolderOrigin;
    /** The chosen folder, as the place where it lies names it. */
    root: string;
    name: string;
    csrfToken: string;
    choice: Choice;
    /** Folders that are out here cannot be ticked. Those that stay out by their name cannot either. */
    within?: Choice;
    disabled?: boolean;
  } = $props();

  type Opened = { folders: FolderList['directories']; next: string; busy: boolean; problem: string };
  const opened = new SvelteMap<string, Opened>();

  $effect.pre(() => {
    if (!opened.has(root)) void open(root);
  });

  // The rules begin below the chosen folder, and the server writes accents in one piece.
  const inRules = (path: string) => (root === '/' ? path.replace(/^\/$/, '') : path.slice(root.length)).normalize('NFC');

  async function open(path: string, cursor = '') {
    const before = opened.get(path);
    const asked: Opened = { folders: before?.folders ?? [], next: before?.next ?? '', busy: true, problem: '' };
    opened.set(path, asked);
    /** Somebody has closed the folder in the meantime, and perhaps opened it again. */
    const over = () => opened.get(path) !== asked;
    try {
      const list = await listFolders(origin, cursor ? { cursor } : { path }, csrfToken);
      if (over()) return;
      opened.set(path, { folders: [...(cursor && before ? before.folders : []), ...list.directories], next: list.next_cursor ?? '', busy: false, problem: '' });
    } catch (error) {
      if (over()) return;
      // The place in a long list is forgotten after a while, so it starts from the top again.
      if (cursor) return void open(path);
      const tooMany = error instanceof APIError && error.status === 413;
      opened.set(path, { folders: [], next: '', busy: false, problem: tooMany ? t.folderChoice.tooMany : t.folderChoice.unreachable });
    }
  }

  const toggle = (path: string) => (opened.has(path) ? opened.delete(path) : void open(path));
</script>

{#snippet folder(path: string, label: string)}
  {@const rule = inRules(path)}
  {@const possible = !hasName(choice, rule) && (!within || (!hasName(within, rule) && (comesIn(within, rule) || isMixed(within, rule))))}
  {@const inside = opened.get(path)}
  <div class="folder">
    {#if path === root}<span class="top"></span>{:else}
      <button type="button" aria-expanded={inside !== undefined} aria-label={t.folderChoice.below(label)} onclick={() => toggle(path)}><Icon name="right" /></button>
    {/if}
    <label>
      <input
        type="checkbox" checked={possible && comesIn(choice, rule)} indeterminate={possible && isMixed(choice, rule)} disabled={disabled || !possible}
        onchange={(event) => (choice = choose(choice, rule, event.currentTarget.checked))}
      />
      <span>{label}</span>
    </label>
  </div>
  {#if inside}
    <ul aria-label={t.folderChoice.below(label)} aria-busy={inside.busy}>
      {#each inside.folders as one (one.path)}<li>{@render folder(one.path, one.name)}</li>{/each}
      {#if inside.problem}
        <li class="note" role="alert">{inside.problem} <button class="text-action" type="button" onclick={() => open(path)}>{t.common.tryAgain}</button></li>
      {:else if inside.next}
        <li class="note"><button class="text-action" type="button" disabled={inside.busy} onclick={() => open(path, inside.next)}>{t.folderChoice.more}</button></li>
      {:else if inside.busy}
        <li class="note">{t.common.loading}</li>
      {:else if inside.folders.length === 0}
        <li class="note">{t.folderChoice.empty}</li>
      {/if}
    </ul>
  {/if}
{/snippet}

<div class="tree">{@render folder(root, name)}</div>

<style>
  .tree {
    max-height: 440px;
    padding: 6px;
    overflow-y: auto;
    border: 1px solid var(--edge);
    border-radius: 10px;
    background: var(--ground);
  }

  ul {
    margin: 0;
    padding-inline-start: 24px;
    list-style: none;
  }

  .tree > ul {
    padding-inline-start: 0;
  }

  .folder {
    display: flex;
    align-items: center;
    border-radius: 8px;
  }

  .folder:hover {
    background: var(--panel);
  }

  .folder button {
    display: grid;
    flex: none;
    width: 44px;
    height: 44px;
    place-items: center;
    color: var(--quiet);
  }

  .folder button :global(svg) {
    width: 18px;
    transition: rotate 0.15s;
  }

  [aria-expanded='true'] :global(svg) {
    rotate: 90deg;
  }

  .top {
    width: 10px;
  }

  label {
    display: flex;
    flex: 1;
    align-items: center;
    min-height: 44px;
    padding-inline-end: 10px;
    gap: 12px;
    overflow-wrap: anywhere;
    cursor: pointer;
  }

  label:has(:disabled) {
    color: var(--quiet);
    cursor: default;
  }

  input {
    flex: none;
    width: 20px;
    height: 20px;
    margin: 0;
    accent-color: var(--thistle);
  }

  .note {
    padding: 10px 10px 10px 44px;
    color: var(--quiet);
  }

  @media (prefers-reduced-motion: reduce) {
    .folder button :global(svg) {
      transition: none;
    }
  }
</style>
