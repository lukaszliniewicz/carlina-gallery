<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import ImportSettings from '#lib/ImportSettings.svelte';
</script>

{#if session.current}<ImportSettings auth={session.current} />{/if}
