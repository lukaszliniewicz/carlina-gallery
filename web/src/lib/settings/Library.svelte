<!-- What the owner and the managers of one library decide about it. -->
<script lang="ts">
  import type { AuthenticatedSession, Membership, PublicConfig } from '../auth';
  import LibrarySearchSettings from '../LibrarySearchSettings.svelte';
  import { settingsProblem } from '../settings-api';
  import { t } from '../text';
  import TimeZoneSettings from '../TimeZoneSettings.svelte';
  import { allow, outsiders, type Outsider } from './approvals';
  import Approvals from './Approvals.svelte';
  import LibraryName from './LibraryName.svelte';

  let { auth, membership, config }: { auth: AuthenticatedSession; membership: Membership; config: PublicConfig } = $props();

  let describing = $state.raw<Outsider[]>([]);
  /** Those that the part about search asks about already. There is one consent for both. */
  let searching = $state.raw<string[]>([]);
  let problem = $state('');

  const others = $derived(describing.filter(({ provider }) => !searching.includes(provider)));

  const asked = $derived(searching.join());

  // Also again when the part about search changes, where the same consent can have been given.
  $effect(() => {
    void asked;
    outsiders(membership.library_id).then((found) => (describing = found), () => { problem = t.approvals.loadProblem; });
  });

  async function save(provider: string, allowed: { uploaded: boolean; source_ids: string[] }) {
    problem = '';
    try {
      describing = await allow(membership.library_id, provider, allowed);
      return true;
    } catch (error) {
      problem = settingsProblem(error, { consent_forbidden: t.approvals.forbidden, provider_not_found: t.approvals.gone }, t.approvals.problem);
      return false;
    }
  }
</script>

<div class="settings-view">
  {#if membership.role === 'owner'}<LibraryName {membership} />{/if}
  {#if config.search_results_enabled}
    <LibrarySearchSettings {auth} {membership} describing={describing.map(({ provider }) => provider)} onasking={(providers) => (searching = providers)} />
  {/if}
  {#if others.length || problem}
    <article class="settings-card settings-form" aria-labelledby="describing-{membership.library_id}">
      <h2 id="describing-{membership.library_id}">{t.approvals.title(membership.library_name)}</h2>
      {#each others as { provider, name, approvals } (provider)}
        <Approvals title={t.approvals.which(name)} help={t.approvals.help} {approvals} onsave={(allowed) => save(provider, allowed)} />
      {/each}
      {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    </article>
  {/if}
  {#if membership.role === 'owner'}<TimeZoneSettings {membership} csrfToken={auth.csrf_token} />{/if}
</div>
