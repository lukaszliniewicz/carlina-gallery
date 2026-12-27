<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import LibrarySearchSettings from '#lib/LibrarySearchSettings.svelte';
  import TimeZoneSettings from '#lib/TimeZoneSettings.svelte';

  const config = $derived(session.config);
</script>

{#if session.current && config}
  {#each session.current.memberships.filter(({ role }) => role === 'owner' || role === 'manager') as membership (membership.library_id)}
    <div class="settings-view">
      {#if config.search_results_enabled}<LibrarySearchSettings auth={session.current} {membership} />{/if}
      {#if membership.role === 'owner'}<TimeZoneSettings {membership} csrfToken={session.current.csrf_token} />{/if}
    </div>
  {/each}
{/if}
