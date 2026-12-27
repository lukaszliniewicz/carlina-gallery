<!-- What can be done with the keyboard. -->
<script lang="ts">
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';

  let { onclose }: { onclose: () => void } = $props();
</script>

<Dialog title={t.keys.title} {onclose}>
  {#each t.keys.groups as { name, keys } (name)}
    <h3>{name}</h3>
    <dl>
      {#each keys as [pressed, meaning] (pressed)}
        <div><dt>{#each pressed.split(' ') as one (one)}<kbd>{one}</kbd>{/each}</dt><dd>{meaning}</dd></div>
      {/each}
    </dl>
  {/each}
</Dialog>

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
