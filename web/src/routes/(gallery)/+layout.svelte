<script lang="ts">
  import Navigation from '#lib/frame/Navigation.svelte';

  let { children } = $props();
</script>

<Navigation />
<div class="page">{@render children()}</div>

<style>
  .page {
    min-height: 100dvh;
    margin-left: var(--side);
  }

  @media (max-width: 700px) {
    .page {
      padding-bottom: calc(64px + env(safe-area-inset-bottom));
    }
  }
</style>
