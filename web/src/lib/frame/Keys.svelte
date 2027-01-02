<!-- What can be done with the keyboard. “?” shows it on every page, also above a photo. -->
<script module lang="ts">
  let open = $state(false);

  export const showKeys = () => void (open = true);
</script>

<script lang="ts">
  import { showSearchHelp } from '../search/Help.svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';

  // Whoever signs in next has not asked for it.
  $effect(() => () => void (open = false));

  function asked(event: KeyboardEvent) {
    if (event.key === '?' && !(event.target instanceof Element && event.target.closest('input, textarea, select'))) showKeys();
  }
</script>

<svelte:window onkeydown={asked} />

{#if open}
  <Dialog title={t.keys.title} onclose={() => (open = false)}>
    {#each t.keys.groups as { name, keys } (name)}
      <h3>{name}</h3>
      <dl>
        {#each keys as [pressed, meaning] (pressed)}
          <div><dt>{#each pressed.split(' ') as one (one)}<kbd>{one}</kbd>{/each}</dt><dd>{meaning}</dd></div>
        {/each}
      </dl>
    {/each}
    <button class="text-action" type="button" onclick={() => { open = false; showSearchHelp(); }}>{t.searchHelp.title}</button>
  </Dialog>
{/if}

<style>
  h3 {
    margin: 20px 0 6px;
    font: 600 16px/1.4 var(--text);
  }

  dl {
    margin: 0;
  }

  div {
    display: flex;
    align-items: baseline;
    padding: 5px 0;
    gap: 14px;
  }

  dt {
    display: flex;
    flex: 0 0 132px;
    gap: 5px;
  }

  dd {
    margin: 0;
  }

  kbd {
    min-width: 28px;
    padding: 2px 7px;
    border: 1px solid var(--line);
    border-radius: 5px;
    background: var(--panel);
    font: inherit;
    font-size: 15px;
    text-align: center;
  }
</style>
