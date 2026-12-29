<!-- The AI services that the gallery works with. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { session } from '../session.svelte';
  import { settingsPages } from '../settings/pages';
  import { t } from '../text';
  import { providers, searchModels, type Provider, type SearchModels } from './api';
  import Connect from './Connect.svelte';
  import OwnModel from './OwnModel.svelte';
  import ProviderCard from './ProviderCard.svelte';
  import SearchModel from './SearchModel.svelte';

  let known = $state.raw<Provider[]>();
  let search = $state.raw<SearchModels>();
  let connecting = $state(false);
  let message = $state('');
  let problem = $state('');
  // An answer that was already under way when something changed is out of date.
  let changes = 0;

  /** The provider whose model answers the searches now */
  const answers = $derived(known?.find(({ models }) => models.some(({ space_id }) => space_id === search?.space_id)));
  const others = $derived(known?.filter(({ kind }) => kind !== 'own') ?? []);
  const pages = $derived(session.current && session.config ? settingsPages(session.current, session.config).map(({ name }) => name) : []);
  const canSearch = $derived(known?.some(({ models }) => models.length) && pages.includes('library'));
  const canDescribe = $derived(known?.some(({ can_describe }) => can_describe) && pages.includes('descriptions'));

  onMount(() => {
    void load();
    const timer = setInterval(() => {
      if (known && (!search || search.next_space_id) && document.visibilityState !== 'hidden') void loadSearch();
    }, 10_000);
    return () => clearInterval(timer);
  });

  async function load() {
    const before = changes;
    try {
      const found = await providers();
      if (before !== changes) return load();
      known = found;
      problem = '';
    } catch {
      problem = t.ai.loadProblem;
      return;
    }
    await loadSearch();
  }

  async function loadSearch() {
    const before = changes;
    try {
      const current = await searchModels();
      if (before === changes) search = current;
    } catch {
      // The providers can be changed without it. The next look follows in a moment.
    }
  }

  function show(providers: Provider[], said = '') {
    known = providers;
    message = said;
    changes += 1;
    void loadSearch();
  }
</script>

<div class="settings-view">
  <p>{t.ai.help}</p>
  {#if message}<p class="form-message success" role="status">{message}</p>{/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}

  {#if known && session.current}
    <OwnModel
      auth={session.current} searches={answers?.kind === 'own'} other={answers?.kind === 'own' ? undefined : answers?.name}
      onchanged={() => { changes += 1; void load(); }}
    />
    {#each others as provider (provider.key)}
      <ProviderCard
        {provider} searches={provider === answers}
        onchanged={(changed) => show(known!.map((one) => (one.key === changed.key ? changed : one)))}
        onremoved={() => show(known!.filter(({ key }) => key !== provider.key), t.ai.removed(provider.name))}
      />
    {/each}
    {#if search}<SearchModel providers={known} {search} onchanged={(changed) => { search = changed; changes += 1; }} />{/if}

    {#if connecting}
      <Connect
        onconnected={(provider) => { connecting = false; show([...known!, provider], t.ai.connected(provider.name)); }}
        oncancel={() => (connecting = false)}
      />
    {:else}
      {#if !others.length}<p>{t.ai.why}</p>{/if}
      <div class="actions">
        {#if canDescribe}<a class="secondary-action" href="/settings/descriptions">{t.ai.toDescriptions}</a>{/if}
        {#if canSearch}<a class="secondary-action" href="/settings/library">{t.ai.toSearch}</a>{/if}
        <button class="secondary-action" type="button" onclick={() => { connecting = true; message = ''; }}>{others.length ? t.ai.another : t.ai.connectTitle}</button>
      </div>
    {/if}
  {/if}
</div>
