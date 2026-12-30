<script lang="ts">
  import Bar from '#lib/frame/Bar.svelte';
  import { session } from '#lib/session.svelte.ts';
  import { t } from '#lib/text/index.ts';

  let { children } = $props();
</script>

{#if session.config?.people}{@render children()}
{:else}<Bar title={t.pages.people} /><main><p>{t.people.off}</p></main>{/if}

<style>
  main {
    padding: 8px 24px 0 8px;
  }

  @media (max-width: 700px) {
    main {
      padding: 8px 12px 0;
    }
  }
</style>
