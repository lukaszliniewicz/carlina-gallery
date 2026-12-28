<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import People from '#lib/settings/People.svelte';
</script>

{#if session.current}<People auth={session.current} />{/if}
