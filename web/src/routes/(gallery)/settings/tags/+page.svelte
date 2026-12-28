<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import Tags from '#lib/settings/Tags.svelte';
</script>

{#if session.current}
  <div class="settings-view">
    {#each session.current.memberships.filter(({ role }) => role === 'owner' || role === 'manager') as membership (membership.library_id)}
      <Tags auth={session.current} {membership} />
    {/each}
  </div>
{/if}
