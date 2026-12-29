<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession, Membership } from './auth';
  import type { Approval } from './settings/approvals';
  import Approvals from './settings/Approvals.svelte';
  import { settingsProblem, settingsRequest } from './settings-api';
  import { t } from './text';

  type Model = {
    space_id: string;
    /** The key of the provider */
    provider: string;
    name: string;
    external: boolean;
    works: boolean;
    ready: number;
    waiting: number;
    failed: number;
    approvals: Approval[];
  };
  /** The first model answers searches. A second one is going to replace it. */
  type Status = { enabled: boolean; paused: boolean; models: Model[] };

  let { auth, membership, describing, onasking }: {
    auth: AuthenticatedSession;
    membership: Membership;
    /** The keys of providers that also describe photos. The consent is for both. */
    describing: string[];
    /** Hears about which providers this part asks. */
    onasking: (providers: string[]) => void;
  } = $props();

  let status = $state<Status | null>(null);
  let enabled = $state(false);
  let busy = $state(false);
  let problem = $state('');

  const id = $props.id();
  const path = $derived(`/api/v1/libraries/${membership.library_id}/search`);
  const model = $derived(status?.models[0]);
  const outside = $derived(status?.enabled && !status.paused ? status.models.filter((entry) => entry.external) : []);
  const refreshAfter = 10_000;
  // An answer that was already under way when something changed is out of date.
  let changes = 0;

  onMount(() => {
    let timer: ReturnType<typeof setTimeout> | undefined;
    let left = false;
    async function refresh() {
      try {
        if (document.visibilityState !== 'hidden') {
          const before = changes;
          const current = await settingsRequest<Status>(path);
          if (before === changes && !left) show(current);
        }
      } catch {
        if (!status) problem = t.searchSettings.loadProblem;
      }
      if (!left) timer = setTimeout(refresh, refreshAfter);
    }
    void refresh();
    return () => {
      left = true;
      clearTimeout(timer);
    };
  });

  function show(current: Status) {
    status = current;
    enabled = current.enabled;
    onasking(outside.map(({ provider }) => provider));
  }

  async function change(change: string, method: 'PUT' | 'POST', failure: string, body?: unknown) {
    busy = true;
    changes += 1;
    problem = '';
    try {
      show(await settingsRequest<Status>(path + change, { method, csrfToken: auth.csrf_token, body }));
      return true;
    } catch (error) {
      if (status) enabled = status.enabled;
      problem = settingsProblem(error, {
        search_settings_forbidden: t.searchSettings.forbidden,
        search_model_changed: t.searchSettings.modelChanged
      }, failure);
      return false;
    } finally {
      changes += 1;
      busy = false;
    }
  }
</script>

<article class="settings-card settings-form" aria-labelledby={`${id}-title`}>
  <h2 id={`${id}-title`}>{t.searchSettings.title(membership.library_name)}</h2>

  {#if status && !model}
    <p>{t.searchSettings.noModel}</p>
    {#if auth.user.system_role === 'admin'}
      <div class="actions"><a class="secondary-action" href="/settings/ai">{t.searchSettings.connect}</a></div>
    {/if}
  {:else}
    <fieldset disabled={!status || busy}>
      <label class="choice">
        <input
          type="checkbox" bind:checked={enabled}
          onchange={() => change('', 'PUT', t.searchSettings.problem, { enabled })}
        />
        <span>
          <strong>{t.searchSettings.find}</strong>
          <small>{t.searchSettings.findHelp} {model ? t.searchSettings.modelLooks(model.name) : ''}</small>
        </span>
      </label>

      {#if status?.enabled && model}
        {#if status.paused}
          <div class="progress" role="status">
            <p>
              {t.searchSettings.paused}
              <button class="text-action" type="button" onclick={() => change('', 'PUT', t.searchSettings.switchOnProblem, { enabled: true })}>{t.searchSettings.switchOn}</button>
            </p>
          </div>
        {:else}
          <div class="progress" role="status">
            {#if !model.works}<p>{t.searchSettings.noAnswer(model.name)}</p>{/if}
            <p>{t.searchSettings.ready(model.ready)}</p>
            {#if model.waiting}<p>{t.searchSettings.waiting(model.waiting)}</p>{/if}
            {#if model.failed}
              <p>
                {t.searchSettings.failed(model.failed)}
                <button class="text-action" type="button" onclick={() => change('/retry', 'POST', t.searchSettings.retryProblem)}>{t.common.tryAgain}</button>
              </p>
            {/if}
          </div>
        {/if}
      {/if}
    </fieldset>

    {#each outside as entry (entry.space_id)}
      <Approvals
        title={entry === model ? t.searchSettings.which(entry.name) : t.searchSettings.whichNext(entry.name)}
        help={describing.includes(entry.provider) ? t.searchSettings.whichHelpBoth : t.searchSettings.whichHelp}
        approvals={entry.approvals}
        onsave={(allowed) => change(`/models/${entry.space_id}`, 'PUT', t.searchSettings.problem, allowed)}
      />
    {/each}
  {/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
</article>
