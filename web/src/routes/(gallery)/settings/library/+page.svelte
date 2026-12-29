<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import Library from '#lib/settings/Library.svelte';
</script>

{#if session.current && session.config}
  {#each session.current.memberships.filter(({ role }) => role === 'owner' || role === 'manager') as membership (membership.library_id)}
    <Library auth={session.current} {membership} config={session.config} />
  {/each}
{/if}
