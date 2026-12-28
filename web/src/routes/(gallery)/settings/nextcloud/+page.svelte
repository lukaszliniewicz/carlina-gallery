<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import NextcloudSettings from '#lib/NextcloudSettings.svelte';
</script>

{#if session.current}<NextcloudSettings auth={session.current} />{/if}
