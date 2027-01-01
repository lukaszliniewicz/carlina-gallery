<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import Progress from '#lib/progress/Progress.svelte';
</script>

{#if session.current && session.config}<Progress auth={session.current} config={session.config} />{/if}
