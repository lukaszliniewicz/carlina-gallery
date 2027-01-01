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
  let busy = $state(false);
  /** How often the consents have been read or changed. Only the latest answer counts. */
  let turns = 0;
  /** Whether that answer is there. */
  let latest = Promise.resolve(true);

  const id = $props.id();
  const others = $derived(providers.filter(({ provider }) => !except.includes(provider)));

  $effect(() => {
    void version;
    void load();
  });

  /** Says whether the page has what is true now. If somebody asks again meanwhile, the later answer decides. */
  export function load() {
    return (latest = read(++turns));
  }

  async function read(turn: number): Promise<boolean> {
    try {
      const found = await outsiders(membership.library_id);
      if (turn !== turns) return latest;
      providers = found;
      problem = '';
      return true;
    } catch {
      if (turn !== turns) return latest;
      problem = t.approvals.loadProblem;
      return false;
    }
  }

  async function save(provider: string, allowed: { uploaded: boolean; source_ids: string[] }) {
    busy = true;
    problem = '';
    const turn = turns;
    try {
      const saved = await allow(membership.library_id, provider, allowed);
      // The part about search has changed something in the meantime, and nobody knows which of the two was first.
      if (turn !== turns) return await load();
      turns += 1;
      latest = Promise.resolve(true);
      providers = saved;
      return true;
    } catch (error) {
      problem = settingsProblem(error, { consent_forbidden: t.approvals.forbidden, provider_not_found: t.approvals.gone }, t.approvals.problem);
      return false;
    } finally {
      busy = false;
    }
  }
</script>

{#if others.length || problem}
  <article class="settings-card settings-form" aria-labelledby="{id}-title">
    <h2 id="{id}-title">{own ? t.approvals.ownTitle(membership.library_name) : t.approvals.title(membership.library_name)}</h2>
    {#each others as { provider, name, looks_again, approvals } (provider)}
      <Approvals
        title={t.approvals.which(name)} help={looks_again ? t.approvals.looksHelp : own ? t.approvals.ownHelp : t.approvals.help} {approvals} {busy}
        onsave={(allowed) => save(provider, allowed)}
      />
    {/each}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  </article>
{/if}
