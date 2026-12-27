<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import AISettings from '#lib/AISettings.svelte';
</script>

{#if session.current}<AISettings auth={session.current} />{/if}
