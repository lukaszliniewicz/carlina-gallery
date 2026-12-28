<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import CaptureDateCandidateBackfill from '#lib/CaptureDateCandidateBackfill.svelte';
  import CaptureTimezoneSettings from '#lib/CaptureTimezoneSettings.svelte';
  import LibrarySearchSettings from '#lib/LibrarySearchSettings.svelte';

  const config = $derived(session.config);
</script>

{#if session.current && config}
  {#each session.current.memberships.filter(({ role }) => role === 'owner' || role === 'manager') as membership (membership.library_id)}
    <div class="settings-view">
      {#if config.search_results_enabled}<LibrarySearchSettings auth={session.current} {membership} />{/if}
      {#if membership.role === 'owner' && config.capture_timezone_enabled}
        <CaptureTimezoneSettings {membership} csrfToken={session.current.csrf_token} />
      {/if}
      {#if membership.role === 'owner' && config.capture_date_candidate_backfill_enabled}
        <CaptureDateCandidateBackfill {membership} csrfToken={session.current.csrf_token} />
      {/if}
    </div>
  {/each}
{/if}
