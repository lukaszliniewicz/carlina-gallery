<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession, Membership } from './auth';
  import { settingsProblem, settingsRequest } from './settings-api';

  /** The uploaded photos of a library have an empty `source_id`. */
  type Approval = { source_id: string; allowed: boolean; outdated: boolean; yours: boolean };
  type Model = {
    space_id: string;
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
  type Source = { source_binding_id: string; kind: string; root_label?: string; connector_display_name?: string; root_path?: string };

  let { auth, membership, onopenproviders }: {
    auth: AuthenticatedSession;
    membership: Membership;
    onopenproviders?: () => void;
  } = $props();

  let status = $state<Status | null>(null);
  let enabled = $state(false);
  let names = $state<Record<string, string>>({});
  /** What somebody has ticked and not saved yet, by model. */
  let choices = $state<Record<string, string[]>>({});
  let busy = $state(false);
  let problem = $state('');

  const id = $props.id();
  const path = $derived(`/api/v1/libraries/${membership.library_id}/search`);
  const model = $derived(status?.models[0]);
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
        if (!status) problem = 'The search settings could not be loaded. Reload the page to try again.';
      }
      if (!left) timer = setTimeout(refresh, refreshAfter);
    }
    void refresh();
    // The rest of the page works without the names.
    settingsRequest<{ sources: Source[] }>('/api/v1/sources').then(({ sources }) => {
      names = Object.fromEntries(sources.map((source) => [source.source_binding_id, nameOf(source)]));
    }, () => {});
    return () => {
      left = true;
      clearTimeout(timer);
    };
  });

  function nameOf(source: Source) {
    if (source.kind === 'local_readonly') return source.root_label || 'Folder on the server';
    const folder = source.root_path?.split('/').filter(Boolean).at(-1);
    return `${source.connector_display_name || 'Nextcloud'}, ${folder ? `folder ${folder}` : 'all files'}`;
  }

  function show(current: Status) {
    status = current;
    enabled = current.enabled;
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
        search_settings_forbidden: 'You cannot decide this. Your role in the library, or the folder, may have changed. Reload the page.',
        search_model_changed: 'The gallery uses another model by now. Reload the page.'
      }, failure);
      return false;
    } finally {
      changes += 1;
      busy = false;
    }
  }

  const ticked = (entry: Model) =>
    choices[entry.space_id] ?? entry.approvals.filter((one) => one.yours && (one.allowed || one.outdated)).map((one) => one.source_id);

  /** Whether saving would change something, or confirm what is out of date. */
  const unsaved = (entry: Model) =>
    entry.approvals.some((one) => one.yours && one.allowed !== ticked(entry).includes(one.source_id));

  function tick(entry: Model, sourceID: string, on: boolean) {
    const others = ticked(entry).filter((one) => one !== sourceID);
    choices[entry.space_id] = on ? [...others, sourceID] : others;
  }

  async function allow(event: SubmitEvent, entry: Model) {
    event.preventDefault();
    const chosen = ticked(entry);
    const saved = await change(`/models/${entry.space_id}`, 'PUT', 'The choice could not be saved. Try again.', {
      uploaded: chosen.includes(''),
      source_ids: chosen.filter((one) => one !== '')
    });
    if (saved) delete choices[entry.space_id];
  }

  function photos(count: number, one: string, many: string) {
    return count === 1 ? `One photo ${one}` : `${count.toLocaleString('en-GB')} photos ${many}`;
  }
</script>

<article class="settings-card settings-form" aria-labelledby={`${id}-title`}>
  <h2 id={`${id}-title`}>Search by meaning in {membership.library_name}</h2>

  {#if status && !model}
    <p>There is no model for search yet.</p>
    {#if onopenproviders}
      <div class="actions"><button class="secondary-action" type="button" onclick={onopenproviders}>Connect one</button></div>
    {/if}
  {:else}
    <fieldset disabled={!status || busy}>
      <label class="choice">
        <input
          type="checkbox" bind:checked={enabled}
          onchange={() => change('', 'PUT', 'The choice could not be saved. Try again.', { enabled })}
        />
        <span>
          <strong>Find photos by what they show</strong>
          <small>You can then search for “children on a beach”, without tags or names.
            {model ? `${model.name} looks at every photo for this, and at new ones as they arrive.` : ''}</small>
        </span>
      </label>

      {#if status?.enabled && model}
        {#if status.paused}
          <div class="progress" role="status">
            <p>
              New photos are waiting, because the person who switched this on no longer manages the library.
              <button type="button" onclick={() => change('', 'PUT', 'The search could not be switched on. Try again.', { enabled: true })}>Switch it on again</button>
            </p>
          </div>
        {:else}
          <div class="progress" role="status">
            {#if !model.works}<p>{model.name} does not answer at the moment.</p>{/if}
            <p>{photos(model.ready, 'can', 'can')} be found.</p>
            {#if model.waiting}<p>{photos(model.waiting, 'is', 'are')} waiting.</p>{/if}
            {#if model.failed}
              <p>
                {photos(model.failed, 'has', 'have')} failed.
                <button type="button" onclick={() => change('/retry', 'POST', 'The photos could not be tried again. Wait a moment and repeat it.')}>Try again</button>
              </p>
            {/if}
          </div>
        {/if}
      {/if}
    </fieldset>

    {#if status?.enabled && !status.paused}
      {#each status.models.filter((entry) => entry.external) as entry (entry.space_id)}
        <form onsubmit={(event) => allow(event, entry)}>
          <fieldset disabled={busy}>
            <legend>
              {entry === model ? `Which photos may ${entry.name} have?` : `The gallery is changing to ${entry.name}. Which photos may it have?`}
            </legend>
            <p>It does not belong to the gallery. It gets a smaller copy of each photo, and the text of every search.</p>
            {#each entry.approvals as approval (approval.source_id)}
              <label class="choice">
                <input
                  type="checkbox" disabled={!approval.yours}
                  checked={approval.yours ? ticked(entry).includes(approval.source_id) : approval.allowed}
                  onchange={(event) => tick(entry, approval.source_id, event.currentTarget.checked)}
                />
                <span>
                  <strong>{approval.source_id ? (names[approval.source_id] ?? 'A folder of somebody else') : 'Uploaded photos'}</strong>
                  {#if !approval.yours}<small>{approval.source_id ? 'Only the person whose folder it is can decide this.' : 'Only an owner or manager of the library can decide this.'}</small>
                  {:else if approval.outdated}<small>Something has changed since you allowed it. Confirm it again.</small>{/if}
                </span>
              </label>
            {/each}
            <div class="actions"><button class="primary-action" type="submit" disabled={!unsaved(entry)}>Save</button></div>
          </fieldset>
        </form>
      {/each}
    {/if}
  {/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
</article>

<style>
  h2 {
    margin: 0 0 18px;
  }

  p {
    margin: 0;
    font-size: 14px;
    line-height: 1.5;
  }

  .actions,
  form {
    margin-top: 18px;
  }

  fieldset .actions {
    margin-top: 0;
  }

  .progress {
    display: grid;
    gap: 4px;
    padding: 14px 16px;
    border-radius: 8px;
    background: var(--paper-deep);
  }

  .progress button {
    padding: 4px;
    border: 0;
    color: var(--purple-deep);
    background: none;
    font: inherit;
    font-weight: 600;
    text-decoration: underline;
    cursor: pointer;
  }
</style>
