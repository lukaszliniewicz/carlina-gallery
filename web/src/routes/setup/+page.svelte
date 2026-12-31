<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import Where from '#lib/setup/Where.svelte';
</script>

{#if session.current}<Where auth={session.current} next={session.current.user.system_role === 'admin' ? '/setup/previews' : '/'} />{/if}
