<!-- Which photos of one library the AI services outside the gallery may have. -->
<script lang="ts">
  import type { Membership } from '../auth';
  import { settingsProblem } from '../settings-api';
  import { t } from '../text';
  import { allow, outsiders, type Outsider } from './approvals';
  import Approvals from './Approvals.svelte';

  let { membership, own = false, version = '', except = [], providers = $bindable([]) }: {
    membership: Membership;
    /** Somebody who does not manage the library only decides about their own folders. */
    own?: boolean;
    /** Another value means that the answers may be out of date. */
    version?: string | number;
    /** Providers that are asked about in another place */
    except?: string[];
    providers?: Outsider[];
  } = $props();

  let problem = $state('');

  const id = $props.id();
  const others = $derived(providers.filter(({ provider }) => !except.includes(provider)));

  $effect(() => {
    void version;
    outsiders(membership.library_id).then((found) => (providers = found), () => { problem = t.approvals.loadProblem; });
  });

  async function save(provider: string, allowed: { uploaded: boolean; source_ids: string[] }) {
    problem = '';
    try {
      providers = await allow(membership.library_id, provider, allowed);
      return true;
    } catch (error) {
      problem = settingsProblem(error, { consent_forbidden: t.approvals.forbidden, provider_not_found: t.approvals.gone }, t.approvals.problem);
      return false;
    }
  }
</script>

{#if others.length || problem}
  <article class="settings-card settings-form" aria-labelledby="{id}-title">
    <h2 id="{id}-title">{own ? t.approvals.ownTitle(membership.library_name) : t.approvals.title(membership.library_name)}</h2>
    {#each others as { provider, name, approvals } (provider)}
      <Approvals
        title={t.approvals.which(name)} help={own ? t.approvals.ownHelp : t.approvals.help} {approvals}
        onsave={(allowed) => save(provider, allowed)}
      />
    {/each}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  </article>
{/if}
