<!-- What is needed less often. A button with this ID as its `popovertarget` opens it. -->
<script lang="ts" module>
  import type { IconName } from './Icon.svelte';

  export type Entry = { icon: IconName; title: string; run: () => void };
</script>

<script lang="ts">
  import Icon from './Icon.svelte';

  let { id, entries, disabled = false }: { id: string; entries: Entry[]; disabled?: boolean } = $props();

  let menu = $state<HTMLElement>();

  function start({ run }: Entry) {
    menu?.hidePopover();
    run();
  }
</script>

<div {id} popover bind:this={menu}>
  {#each entries as entry (entry.icon)}
    <button type="button" {disabled} onclick={() => start(entry)}><Icon name={entry.icon} />{entry.title}</button>
  {/each}
</div>

<style>
  [popover] {
    position: fixed;
    inset: calc(var(--bar) - 4px) 16px auto auto;
    width: 268px;
    margin: 0;
    padding: 8px;
    border: 1px solid var(--line);
    border-radius: 10px;
    color: var(--ink);
    background: var(--ground);
    box-shadow: var(--shade);
  }

  button {
    display: flex;
    align-items: center;
    width: 100%;
    min-height: 44px;
    padding: 0 12px;
    gap: 12px;
    border-radius: 8px;
    text-align: start;
  }

  button:hover {
    background: var(--press);
  }

  button:disabled {
    opacity: 0.6;
  }

  @media (max-width: 700px) {
    [popover] {
      right: 8px;
    }

    /* Where the button for it is at the lower edge */
    :global(.at-the-bottom) > [popover] {
      inset: auto 8px calc(70px + env(safe-area-inset-bottom)) auto;
    }
  }
</style>
