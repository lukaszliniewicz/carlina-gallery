<!-- What the owner and the managers of one library decide about it. -->
<script lang="ts">
  import type { AuthenticatedSession, Membership, PublicConfig } from '../auth';
  import LibrarySearchSettings from '../LibrarySearchSettings.svelte';
  import TimeZoneSettings from '../TimeZoneSettings.svelte';
  import type { Outsider } from './approvals';
  import Consents from './Consents.svelte';
  import LibraryName from './LibraryName.svelte';

  let { auth, membership, config }: { auth: AuthenticatedSession; membership: Membership; config: PublicConfig } = $props();

  let describing = $state.raw<Outsider[]>([]);
  /** Those that the part about search asks about already. There is one consent for both. */
  let searching = $state.raw<string[]>([]);
  let consents = $state<Consents>();
</script>

<div class="settings-view">
  {#if membership.role === 'owner'}<LibraryName {membership} />{/if}
  {#if config.search_results_enabled}
    <LibrarySearchSettings {auth} {membership} {describing} onasking={(providers) => (searching = providers)} onallowed={() => consents?.load()} />
  {/if}
  <!-- The part about search can have changed the same consent. -->
  <Consents bind:this={consents} {membership} version={searching.join()} except={searching} bind:providers={describing} />
  {#if membership.role === 'owner'}<TimeZoneSettings {membership} csrfToken={auth.csrf_token} />{/if}
</div>
