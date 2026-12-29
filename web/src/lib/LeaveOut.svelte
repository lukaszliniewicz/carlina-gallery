<!-- What of a folder comes in: ticks for the folders in it, names to leave out, and under "Advanced" every rule as it is. -->
<script lang="ts">
  import { choiceFrom, everything, leaveOut, rulesFrom, type Choice, type Rules } from './folder-choice';
  import FolderTree from './FolderTree.svelte';
  import RuleList from './RuleList.svelte';
  import type { FolderOrigin, SourceSelectionDecision } from './sources';
  import { t } from './text';
  import Icon from './ui/Icon.svelte';

  let { origin, root, name, csrfToken, rules = $bindable(), within, disabled = false, ask }: {
    origin: FolderOrigin;
    /** The chosen folder, as the place where it lies names it. */
    root: string;
    name: string;
    csrfToken: string;
    rules: Rules;
    /** What is out here cannot be let in. */
    within?: Choice;
    disabled?: boolean;
    /** What the rules say about a path. Only the server knows that, and only for a folder that is in the gallery. */
    ask?: (path: string) => Promise<SourceSelectionDecision>;
  } = $props();

  const id = $props.id();
  const choice = $derived(choiceFrom(rules));
  let typed = $state('');
  let field = $state<HTMLInputElement>();

  // Otherwise somebody would save, and what they have typed last would be lost.
  $effect(() => field?.setCustomValidity(typed.includes('/') ? t.folderChoice.names.slash : typed.trim() ? t.folderChoice.names.addFirst : ''));

  function add() {
    if (!choice || typed.includes('/')) return void field?.reportValidity();
    rules = rulesFrom(leaveOut(choice, typed));
    typed = '';
  }

  function letIn(left: string) {
    rules = rulesFrom({ ...choice!, names: choice!.names.filter((one) => one !== left) });
    field?.focus();
  }
</script>

{#if choice}
  <FolderTree {origin} {root} {name} {csrfToken} bind:choice={() => choice, (next) => (rules = rulesFrom(next))} {within} {disabled} />
  <div class="names">
    <label for="{id}-name">{t.folderChoice.names.label}</label>
    <div>
      <input
        id="{id}-name" bind:this={field} bind:value={typed} {disabled} autocomplete="off" autocapitalize="off" spellcheck="false" maxlength="200" aria-describedby="{id}-help"
        onkeydown={(event) => { if (event.key === 'Enter') { event.preventDefault(); add(); } }}
      />
      <button class="secondary-action" type="button" disabled={disabled || !typed.trim()} onclick={add}>{t.folderChoice.names.add}</button>
    </div>
    <small id="{id}-help">{t.folderChoice.names.help}</small>
    {#if choice.names.length}
      <ul aria-label={t.folderChoice.names.label}>
        {#each choice.names as left (left)}
          <li>{left}<button type="button" {disabled} aria-label={t.folderChoice.names.remove(left)} onclick={() => letIn(left)}><Icon name="close" /></button></li>
        {/each}
      </ul>
    {/if}
  </div>
{:else}
  <div class="notice">
    <p>{t.folderChoice.byHand}</p>
    <button class="secondary-action" type="button" {disabled} onclick={() => (rules = rulesFrom(everything))}>{t.folderChoice.instead}</button>
  </div>
{/if}
<details>
  <summary><Icon name="right" />{t.rules.title}</summary>
  <RuleList bind:rules {disabled} {ask} />
</details>

<style>
  .names {
    display: grid;
    width: 100%;
    gap: 6px;
  }

  label {
    font-weight: 600;
  }

  small {
    color: var(--quiet);
  }

  .names > div {
    display: flex;
    gap: 8px;
  }

  input {
    flex: 1;
    min-width: 0;
    min-height: 46px;
    padding: 8px 12px;
    border: 1px solid var(--edge);
    border-radius: 8px;
    background: var(--ground);
  }

  ul {
    display: flex;
    flex-wrap: wrap;
    margin: 4px 0 0;
    padding: 0;
    gap: 8px;
    list-style: none;
  }

  li {
    display: flex;
    align-items: center;
    padding-inline-start: 14px;
    border: 1px solid var(--line);
    border-radius: 10px;
    background: var(--ground);
    overflow-wrap: anywhere;
  }

  li button {
    display: grid;
    flex: none;
    width: 44px;
    height: 44px;
    place-items: center;
  }

  li button :global(svg) {
    width: 16px;
  }

  .notice {
    display: grid;
    padding: 14px 16px;
    gap: 12px;
    justify-items: start;
    border-radius: 10px;
    background: var(--panel);
  }

  .notice .secondary-action {
    background: var(--ground);
  }

  details {
    width: 100%;
  }

  summary {
    display: flex;
    align-items: center;
    min-height: 44px;
    gap: 8px;
    list-style: none;
    cursor: pointer;
  }

  summary::-webkit-details-marker {
    display: none;
  }

  summary :global(svg) {
    width: 18px;
  }

  [open] > summary :global(svg) {
    rotate: 90deg;
  }
</style>
