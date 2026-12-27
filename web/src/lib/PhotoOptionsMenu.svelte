<script lang="ts">
  import type { Snippet } from 'svelte';
  import ActionIcon from './ActionIcon.svelte';

  let { id, label, children }: { id: string; label: string; children: Snippet } = $props();
</script>

<button class="secondary-action compact-action" type="button" aria-label={label} title={label} popovertarget={id}><ActionIcon name="more" /></button>
<div {id} class="gallery-options-popover" popover="auto" role="region" aria-label={label}>
  <div class="options-heading"><strong>{label}</strong><button class="quiet-action compact-action" type="button" aria-label={`Close ${label.toLowerCase()}`} title="Close" popovertarget={id} popovertargetaction="hide"><ActionIcon name="close" /></button></div>
  {@render children()}
</div>

<style>
  .options-heading { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
</style>
