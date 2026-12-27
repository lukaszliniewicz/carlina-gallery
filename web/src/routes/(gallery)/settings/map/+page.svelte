<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import MapSettings from '#lib/MapSettings.svelte';
</script>

{#if session.current}<MapSettings auth={session.current} />{/if}
