<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import More from '#lib/setup/More.svelte';
</script>

{#if session.current?.user.system_role === 'admin'}<More auth={session.current} />{/if}
