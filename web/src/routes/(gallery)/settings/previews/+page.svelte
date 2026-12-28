<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import PreviewSettings from '#lib/PreviewSettings.svelte';
</script>

{#if session.current}<PreviewSettings auth={session.current} />{/if}
