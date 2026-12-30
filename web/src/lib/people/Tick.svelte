<!-- The ring beside somebody who can be chosen. -->
<script lang="ts">
  import Icon from '../ui/Icon.svelte';

  let { on }: { on: boolean } = $props();
</script>

<i class={{ on }}><Icon name="tick" /></i>

<style>
  i {
    display: grid;
    width: 24px;
    height: 24px;
    border: 2px solid var(--quiet);
    border-radius: 50%;
    color: transparent;
    background: var(--ground);
    place-items: center;
  }

  i :global(svg) {
    width: 15px;
    height: 15px;
    stroke-width: 3.2;
  }

  .on {
    border-color: var(--thistle);
    color: var(--on-thistle);
    background: var(--thistle);
  }
</style>
