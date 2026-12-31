<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import Look from '#lib/setup/Look.svelte';
</script>

{#if session.current?.user.system_role === 'admin'}<Look auth={session.current} next="/setup/more" />{/if}
