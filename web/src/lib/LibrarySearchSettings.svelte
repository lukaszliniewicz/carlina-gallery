<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession, Membership } from './auth';
  import { LiveSetting } from './live-setting.svelte';
  import type { Approval, Outsider } from './settings/approvals';
  import Approvals from './settings/Approvals.svelte';
  import { t } from './text';

  type Model = {
    space_id: string;
    /** The key of the provider */
    provider: string;
    name: string;
    external: boolean;
    works: boolean;
    /** The files of the gallery's own model are still on their way. */
    fetching: boolean;
    ready: number;
    waiting: number;
    failed: number;
    approvals: Approval[];
  };
  /** The first model answers searches. A second one is going to replace it. */
  type Status = { enabled: boolean; paused: boolean; models: Model[] };

  let { auth, membership, describing, onasking, onallowed }: {
    auth: AuthenticatedSession;
    membership: Membership;
    /** Providers that also describe photos. The consent is for both, but only one of the two can be out of date. */
    describing: Outsider[];
    /** Hears about which providers this part asks. */
    onasking: (providers: string[]) => void;
    /** A consent has changed. This part waits until `describing` has it, and hears whether that worked. */
    onallowed: () => Promise<boolean> | undefined;
  } = $props();

  let enabled = $state(false);
  let allowing = $state(false);

  const id = $props.id();
  // The page has one of these for each library, so the library stays the same.
  // svelte-ignore state_referenced_locally
  const setting = new LiveSetting<Status>(`/api/v1/libraries/${membership.library_id}/search`, t.searchSettings.loadProblem, (current) => {
    enabled = current.enabled;
    onasking(outside.map(({ provider }) => provider));
  });
  const status = $derived(setting.status);
  const model = $derived(status?.models[0]);
  const outside = $derived(status?.enabled && !status.paused ? status.models.filter((entry) => entry.external) : []);

  onMount(() => setting.follow(10));

  const change = (method: 'PUT' | 'POST', below: string, failure: string, body?: unknown) =>
    setting.change(auth.csrf_token, method, below, failure, {
      body,
      texts: { search_settings_forbidden: t.searchSettings.forbidden, search_model_changed: t.searchSettings.modelChanged }
    });

  async function allow({ space_id }: Model, allowed: unknown) {
    allowing = true;
    try {
      return (await change('PUT', `/models/${space_id}`, t.searchSettings.problem, allowed)) && (await onallowed()) !== false;
    } finally {
      allowing = false;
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
    <fieldset disabled={!status || setting.busy}>
      <label class="choice">
        <input
          type="checkbox" bind:checked={enabled}
          onchange={() => change('PUT', '', t.searchSettings.problem, { enabled })}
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
              <button class="text-action" type="button" onclick={() => change('PUT', '', t.searchSettings.switchOnProblem, { enabled: true })}>{t.searchSettings.switchOn}</button>
            </p>
          </div>
        {:else}
          <div class="progress" role="status">
            {#if model.fetching}
              <p>{t.searchSettings.fetching(model.name)}</p>
            {:else if !model.works}
              <p>{t.searchSettings.noAnswer(model.name)}</p>
            {/if}
            <p>{t.searchSettings.ready(model.ready)}</p>
            {#if model.waiting}<p>{t.searchSettings.waiting(model.waiting)}</p>{/if}
            {#if model.failed}
              <p>
                {t.searchSettings.failed(model.failed)}
                <button class="text-action" type="button" onclick={() => change('POST', '/retry', t.searchSettings.retryProblem)}>{t.common.tryAgain}</button>
              </p>
            {/if}
          </div>
        {/if}
      {/if}
    </fieldset>

    {#each outside as entry (entry.space_id)}
      {@const both = describing.find(({ provider }) => provider === entry.provider)}
      <Approvals
        title={entry === model ? t.searchSettings.which(entry.name) : t.searchSettings.whichNext(entry.name)}
        help={both ? t.searchSettings.whichHelpBoth : t.searchSettings.whichHelp}
        approvals={both?.approvals ?? entry.approvals}
        busy={setting.busy || allowing}
        onsave={(allowed) => allow(entry, allowed)}
      />
    {/each}
  {/if}
  {#if setting.problem}<p class="form-message error" role="alert">{setting.problem}</p>{/if}
</article>
