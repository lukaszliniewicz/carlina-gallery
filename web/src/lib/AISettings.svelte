<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession } from './auth';
  import { settingsProblem, settingsRequest } from './settings-api';
  import VisualAnalysisView from './VisualAnalysisView.svelte';

  type Kind = 'openclip' | 'vertex' | 'llama_cpp' | 'openai_multimodal';
  type Provider = {
    key: string;
    kind: Kind;
    name: string;
    endpoint: string;
    has_credential: boolean;
    timeout_seconds: number;
    can_describe: boolean;
    models: { space_id: string; name: string; dimension: number; state: 'ready' | 'checking' | 'unavailable'; problem: string }[];
  };

  /** The next model takes over from the first one when it knows all photos. The numbers are those of the next one. */
  type SearchModels = { space_id: string; next_space_id: string; ready: number; waiting: number; failed: number; libraries_to_allow: number };

  let { auth, onopenlibraries }: { auth: AuthenticatedSession; onopenlibraries?: () => void } = $props();

  let providers = $state<Provider[] | null>(null);
  let choice = $state<'local' | 'google' | 'own'>('local');
  let ownKind = $state<Kind>('openai_multimodal');
  let endpoint = $state('');
  let model = $state('');
  let credential = $state('');
  let adding = $state(false);
  let editing = $state<{ key: string; name: string; endpoint: string; timeout: number; credential: string } | null>(null);
  let busy = $state('');
  let success = $state('');
  let problem = $state('');
  let changes = $state(0);
  let search = $state<SearchModels | null>(null);
  let searchModel = $state('');

  const problems: Record<string, string> = {
    invalid_provider: 'Check the address: it has to start with https:// or http:// and end after the name or the port.',
    provider_already_connected: 'This model is already connected.',
    provider_unreachable: 'Nothing answers at this address. Check the spelling, and whether the service is running.',
    provider_certificate: 'The service has no valid certificate for this address.',
    provider_insecure_address: 'This address leads to the internet without encryption. Use one that starts with https://',
    provider_rejected_key: 'The provider does not accept this key.',
    provider_model_not_found: 'The provider has no model with this name.',
    provider_no_images: 'This model answers, but it cannot see pictures.',
    provider_model_changed: 'A different model answers under this name now. Save the provider again to use it.',
    provider_changed: 'Somebody else has just changed this provider. Reload the page to see how it is now.',
    provider_failed: 'The provider answered with an error. Try again later.',
    credential_required: 'Enter the key again. It is only ever sent to the address it was saved for.'
  };
  const states = { ready: 'Ready', checking: 'Being checked', unavailable: 'Not available' };

  const models = $derived(
    (providers ?? []).flatMap((provider) => provider.models.map((entry) => ({ id: entry.space_id, name: provider.name, model: entry.name })))
  );
  const nameOfModel = (id: string) => models.find((entry) => entry.id === id)?.name ?? 'The former model';

  onMount(() => {
    void load();
    const timer = setInterval(() => {
      if (search?.next_space_id && !busy && document.visibilityState !== 'hidden') void loadSearch();
    }, 10_000);
    return () => clearInterval(timer);
  });

  async function load() {
    try {
      ({ providers } = await settingsRequest<{ providers: Provider[] }>('ai'));
      adding = providers.length === 0;
    } catch {
      problem = 'The AI providers could not be loaded. Reload the page to try again.';
      return;
    }
    await loadSearch();
  }

  async function loadSearch() {
    const before = changes;
    try {
      const current = await settingsRequest<SearchModels>('ai/search');
      if (before === changes) showSearch(current);
    } catch {
      // The providers can be changed without it. The next look may succeed.
    }
  }

  function showSearch(current: SearchModels) {
    // A choice that was not saved yet stays.
    if (!search || searchModel === (search.next_space_id || search.space_id)) searchModel = current.next_space_id || current.space_id;
    search = current;
  }

  /** Runs one change and shows how it went. */
  async function change(name: string, failure: string, action: () => Promise<string>) {
    if (busy) return;
    busy = name;
    success = '';
    problem = '';
    try {
      success = await action();
      changes += 1;
      void loadSearch();
    } catch (error) {
      problem = settingsProblem(error, problems, failure);
    } finally {
      busy = '';
    }
  }

  function send(path: string, method: 'POST' | 'PUT' | 'DELETE', body?: unknown) {
    return settingsRequest<Provider>(`ai/providers${path}`, { method, csrfToken: auth.csrf_token, body });
  }

  function replace(provider: Provider) {
    providers = (providers ?? []).map((known) => (known.key === provider.key ? provider : known));
  }

  function connect(event: SubmitEvent) {
    event.preventDefault();
    void change('connect', 'The provider could not be connected. Try again.', async () => {
      const provider = await send('', 'POST', {
        kind: choice === 'local' ? 'openclip' : choice === 'google' ? 'vertex' : ownKind,
        ...(choice !== 'google' && { endpoint: endpoint.trim().replace(/\/+$/, '') }),
        ...(credential && { credential }),
        ...(choice === 'own' && { model: { id: model.trim() } })
      });
      providers = [...(providers ?? []), provider];
      adding = false;
      endpoint = model = credential = '';
      return `${provider.name} is connected. No photos have been sent yet: you choose what to process.`;
    });
  }

  function save(event: SubmitEvent) {
    event.preventDefault();
    const { key, name, endpoint: address, timeout, credential: replacement } = editing!;
    void change('save', 'The change could not be saved. Try again.', async () => {
      replace(await send(`/${key}`, 'PUT', {
        name: name.trim(),
        endpoint: address.trim().replace(/\/+$/, ''),
        timeout_seconds: timeout,
        ...(replacement && { credential: replacement })
      }));
      editing = null;
      return 'Saved.';
    });
  }

  function check(provider: Provider) {
    void change(`check ${provider.key}`, 'The provider could not be checked. Try again.', async () => {
      const checked = await send(`/${provider.key}/check`, 'POST');
      replace(checked);
      return checked.models.every((entry) => entry.state === 'ready') ? `${checked.name} works.` : '';
    });
  }

  function remove(provider: Provider) {
    const searches = provider.models.some((entry) => entry.space_id === search?.space_id);
    if (!confirm(`Remove ${provider.name}? ${searches ? 'Nobody can search by meaning until you connect it again or choose another model.' : 'You can connect it again later.'}`)) return;
    void change('remove', 'The provider could not be removed. Try again.', async () => {
      await send(`/${provider.key}`, 'DELETE');
      providers = (providers ?? []).filter((known) => known.key !== provider.key);
      adding = providers.length === 0;
      return `${provider.name} has been removed.`;
    });
  }

  function chooseModel(id: string) {
    void change('choose', 'The model could not be changed. Try again.', async () => {
      const current = await settingsRequest<SearchModels>('ai/search', { method: 'PUT', csrfToken: auth.csrf_token, body: { space_id: id } });
      search = current;
      searchModel = current.next_space_id || current.space_id;
      return '';
    });
  }

  async function readKeyFile(event: Event) {
    credential = (await (event.currentTarget as HTMLInputElement).files?.[0]?.text()) ?? '';
  }

  function choose() {
    endpoint = model = credential = problem = '';
  }
</script>

<section class="settings-view" aria-labelledby="ai-settings-title">
  <header class="settings-heading">
    <div>
      <h1 id="ai-settings-title">AI providers</h1>
      <p>
        With a model you can search for what photos show, and have them described and tagged. The gallery works without one.
      </p>
    </div>
  </header>

  {#if success}<p class="form-message success" role="status">{success}</p>{/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}

  {#each providers ?? [] as provider (provider.key)}
    <article class="settings-card settings-form" aria-labelledby={`provider-${provider.key}`}>
      <h2 id={`provider-${provider.key}`}>{provider.name}</h2>
      <ul>
        {#each provider.models as entry (entry.space_id)}
          <li>
            <span class="state" class:ready={entry.state === 'ready'} class:unavailable={entry.state === 'unavailable'}>{states[entry.state]}</span>
            {entry.name}
            {#if entry.problem}<small>{problems[entry.problem] ?? problems.provider_failed}</small>{/if}
          </li>
        {/each}
      </ul>
      {#if editing?.key === provider.key}
        <form onsubmit={save}>
          <fieldset disabled={busy !== ''}>
            <div class="field"><label for="provider-name">Name</label><input id="provider-name" bind:value={editing.name} required maxlength="100" /></div>
            {#if provider.kind !== 'vertex'}
              <div class="field"><label for="provider-address">Address</label><input id="provider-address" bind:value={editing.endpoint} required maxlength="2048" spellcheck="false" /></div>
            {/if}
            <div class="field">
              <label for="provider-key">New key</label>
              <input id="provider-key" type="password" bind:value={editing.credential} autocomplete="new-password" placeholder={provider.has_credential ? 'Leave empty to keep the present one' : ''} />
            </div>
            <div class="field">
              <label for="provider-timeout">Longest wait for an answer, in seconds</label>
              <input id="provider-timeout" type="number" bind:value={editing.timeout} min="1" max="300" required />
            </div>
            <div class="actions">
              <button class="primary-action" type="submit">{busy === 'save' ? 'Testing and saving…' : 'Save'}</button>
              <button class="secondary-action" type="button" onclick={() => (editing = null)}>Cancel</button>
            </div>
          </fieldset>
        </form>
      {:else}
        <div class="actions">
          <button class="secondary-action" type="button" disabled={busy !== ''} onclick={() => check(provider)}>{busy === `check ${provider.key}` ? 'Checking…' : 'Check again'}</button>
          <button
            class="secondary-action" type="button" disabled={busy !== ''}
            onclick={() => (editing = { key: provider.key, name: provider.name, endpoint: provider.endpoint, timeout: provider.timeout_seconds, credential: '' })}
          >Change</button>
          <button class="secondary-action" type="button" disabled={busy !== ''} onclick={() => remove(provider)}>Remove</button>
        </div>
      {/if}
    </article>
  {/each}

  {#if search && (models.length > 1 || search.next_space_id)}
    <form class="settings-card settings-form" onsubmit={(event) => { event.preventDefault(); chooseModel(searchModel); }}>
      <fieldset disabled={busy !== ''}>
        <legend>Which model should search use?</legend>
        {#each models as entry (entry.id)}
          <label class="choice">
            <input type="radio" name="search-model" value={entry.id} bind:group={searchModel} />
            <span><strong>{entry.name}</strong><small>{entry.model}{entry.id === search.space_id ? ', in use now' : ''}</small></span>
          </label>
        {/each}
        {#if search.next_space_id}
          <div class="progress" role="status">
            <p>
              {nameOfModel(search.next_space_id)} is looking at the photos: {search.ready.toLocaleString('en-GB')} done, {search.waiting.toLocaleString('en-GB')} to go{search.failed ? `, ${search.failed.toLocaleString('en-GB')} failed` : ''}.
              Until it knows them all, {nameOfModel(search.space_id)} answers searches.
            </p>
            {#if search.libraries_to_allow}
              <p>
                {search.libraries_to_allow === 1 ? 'One library has' : `${search.libraries_to_allow.toLocaleString('en-GB')} libraries have`}
                not allowed it to have photos yet. Until that is done, or search is switched off there, the model does not change.
              </p>
            {/if}
          </div>
        {/if}
        <div class="actions">
          <button class="primary-action" type="submit" disabled={!searchModel || searchModel === (search.next_space_id || search.space_id)}>Change the model</button>
          {#if search.next_space_id}<button class="secondary-action" type="button" onclick={() => chooseModel(search!.space_id)}>Stay with {nameOfModel(search.space_id)}</button>{/if}
        </div>
      </fieldset>
    </form>
  {/if}

  {#if providers?.length && !adding}
    <div class="settings-form"><div class="actions">
      {#if onopenlibraries}<button class="primary-action" type="button" onclick={onopenlibraries}>Switch search on for a library</button>{/if}
      <button class="secondary-action" type="button" onclick={() => (adding = true)}>Connect another provider</button>
    </div></div>
  {/if}

  {#if adding}
    <form class="settings-card settings-form" onsubmit={connect}>
      <fieldset disabled={busy !== ''}>
        <legend>Connect a provider</legend>

        <label class="choice">
          <input type="radio" name="provider" value="local" bind:group={choice} onchange={choose} />
          <span>
            <strong>Search service on your own computer</strong>
            <small>The search service that belongs to the gallery. Photos stay at home, and it needs no graphics card.</small>
          </span>
        </label>
        <label class="choice">
          <input type="radio" name="provider" value="google" bind:group={choice} onchange={choose} />
          <span>
            <strong>Google Cloud</strong>
            <small>Gemini through Vertex AI, for search, descriptions and tags. Google charges for it and receives the photos you process.</small>
          </span>
        </label>
        <label class="choice">
          <input type="radio" name="provider" value="own" bind:group={choice} onchange={choose} />
          <span>
            <strong>Another model for search</strong>
            <small>Any model that turns pictures into vectors, behind llama.cpp or a server that follows the OpenAI interface.</small>
          </span>
        </label>

        {#if choice === 'google'}
          <div class="field">
            <label for="google-key">Key file of a service account</label>
            <input id="google-key" type="file" accept=".json,application/json" onchange={readKeyFile} required />
            <small>A JSON file from the Google Cloud console. It is stored encrypted and never shown again.</small>
          </div>
        {:else}
          <div class="field">
            <label for="new-address">Address</label>
            <input
              id="new-address" type="text" inputmode="url" bind:value={endpoint} required maxlength="2048" spellcheck="false" autocomplete="off"
              placeholder={choice === 'local' ? 'http://192.168.1.20:8096' : 'https://models.example.com'}
            />
          </div>
          {#if choice === 'own'}
            <div class="field">
              <label for="new-model">Name of the model</label>
              <input id="new-model" type="text" bind:value={model} required maxlength="200" spellcheck="false" autocomplete="off" />
            </div>
            <div class="field">
              <label for="new-kind">Interface</label>
              <select id="new-kind" bind:value={ownKind}>
                <option value="openai_multimodal">OpenAI</option>
                <option value="llama_cpp">llama.cpp</option>
              </select>
            </div>
          {/if}
          <div class="field">
            <label for="new-key">Key, if it needs one</label>
            <input id="new-key" type="password" bind:value={credential} autocomplete="new-password" />
          </div>
        {/if}

        <div class="actions">
          <button class="primary-action" type="submit">{busy === 'connect' ? 'Testing the connection…' : 'Connect'}</button>
          {#if providers?.length}<button class="secondary-action" type="button" onclick={() => (adding = false)}>Cancel</button>{/if}
        </div>
      </fieldset>
    </form>
  {/if}

  {#if providers?.some((provider) => provider.can_describe)}
    <VisualAnalysisView {auth} refreshKey={changes} />
  {/if}
</section>

<style>
  header p {
    max-width: 60ch;
    margin: 0;
    color: var(--ink-soft);
    font-size: 14px;
    line-height: 1.6;
  }

  h2 {
    margin: 0 0 12px;
  }

  ul {
    margin: 0 0 18px;
    padding: 0;
    list-style: none;
    font-size: 14px;
    line-height: 1.7;
  }

  .progress {
    display: grid;
    gap: 4px;
    padding: 14px 16px;
    border-radius: 8px;
    background: var(--paper-deep);
  }

  .progress p {
    margin: 0;
    font-size: 14px;
    line-height: 1.5;
  }

  .state {
    margin-right: 8px;
    color: var(--ink-soft);
    font-weight: 600;
  }

  .state.ready {
    color: var(--green);
  }

  .state.unavailable {
    color: var(--danger);
  }
</style>
