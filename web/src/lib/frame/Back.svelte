<!-- The way back in front of a title -->
<script lang="ts">
  import Icon from '../ui/Icon.svelte';

  let { href, label }: { href: string; label: string } = $props();
</script>

<a {href} aria-label={label} title={label}><Icon name="back" /></a>

<style>
  a {
    display: grid;
    flex: none;
    width: 44px;
    height: 44px;
    margin-right: -8px;
    border-radius: 8px;
    place-items: center;
  }

  a:hover {
    background: var(--press);
  }
</style>
