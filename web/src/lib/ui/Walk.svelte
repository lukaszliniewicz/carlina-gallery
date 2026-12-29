<!-- The list of folders in the one that is open, with the way back up above it. -->
<script lang="ts">
  import { tick } from 'svelte';
  import { t } from '../text';
  import Icon from './Icon.svelte';

  type Step = { key: string; name: string };

  let { way, here, folders, busy, problem, note, onopen, onagain, onmore }: {
    /** From the first folder down to the open one */
    way: Step[];
    /** The open folder, once it is certain that there is one. */
    here?: string;
    folders: Step[];
    busy: boolean;
    problem?: string;
    note?: string;
    onopen: (key: string) => Promise<void>;
    onagain: () => void;
    /** If there are more folders than these. */
    onmore?: () => void;
  } = $props();

  /** The button of the folder is gone, so the keyboard goes on from the name of the folder. */
  async function enter(event: MouseEvent & { currentTarget: HTMLElement }, wanted: string) {
    const walk = event.currentTarget.closest('.walk');
    await onopen(wanted);
    await tick();
    if (document.activeElement === document.body) walk?.querySelector<HTMLElement>('[aria-current]')?.focus();
  }
</script>

<div class="walk" role="group" aria-label={t.picker.folder} aria-busy={busy}>
  <nav aria-label={t.picker.above}>
    {#each way as { key, name }, index (key)}
      {#if index}<Icon name="right" />{/if}
      <button type="button" onclick={() => onopen(key)} aria-current={key === here ? 'location' : undefined}>{name}</button>
    {/each}
  </nav>
  {#if problem}<p role="alert">{problem} <button class="text-action" type="button" onclick={onagain}>{t.common.tryAgain}</button></p>
  {:else if note}<p>{note}</p>{/if}
  <ul>
    {#each folders as { key, name } (key)}
      <li><button type="button" onclick={(event) => enter(event, key)}><Icon name="folder" />{name}</button></li>
    {/each}
    {#if onmore}<li><button type="button" disabled={busy} onclick={onmore}>{t.picker.more}</button></li>{/if}
  </ul>
</div>

<style>
  .walk {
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
    min-height: 53px;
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
