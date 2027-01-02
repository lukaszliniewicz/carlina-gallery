<script lang="ts">
  import Keys from '#lib/frame/Keys.svelte';
  import Navigation from '#lib/frame/Navigation.svelte';
  import Help from '#lib/search/Help.svelte';
  import UploadPanel from '#lib/uploads/UploadPanel.svelte';

  let { children } = $props();
</script>

<Navigation />
<div class="page">{@render children()}</div>
<UploadPanel />
<Keys />
<Help />

<style>
  .page {
    min-height: 100dvh;
    margin-left: var(--side);
    padding-left: var(--inset);
  }

  @media (max-width: 700px) {
    .page {
      padding-bottom: calc(64px + env(safe-area-inset-bottom));
    }
  }
</style>
