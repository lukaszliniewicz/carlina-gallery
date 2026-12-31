<script lang="ts">
  import { onMount } from 'svelte';
  import AddFolder from './AddFolder.svelte';
  import { listConnectors, type AuthenticatedSession, type ConnectorAccount } from './auth';
  import PhotoFolder from './PhotoFolder.svelte';
  import Consents from './settings/Consents.svelte';
  import { listConfiguredLocalRoots, listSources, sourcePermissions, type LocalSourceRoot, type SourceBinding } from './sources';
  import { t } from './text';

  let { auth, nextcloudEnabled }: { auth: AuthenticatedSession; nextcloudEnabled: boolean } = $props();

  let sources = $state<SourceBinding[] | null>(null);
  let connectors = $state<ConnectorAccount[]>([]);
  let roots = $state<LocalSourceRoot[]>([]);
  let problem = $state('');
  let adding = $state(false);

  const administrator = $derived(auth.user.system_role === 'admin');
  const origins = $derived([
    ...connectors.map((account) => ({ name: t.sources.inNextcloud(account.display_name || account.login_name), where: { account: account.id } })),
    ...roots.map((root) => ({ name: t.sources.onServer(root.label), where: { server: root.id } }))
  ]);
  const mayAdd = $derived(auth.memberships.some(({ role }) => role !== 'viewer'));

  let timer: ReturnType<typeof setTimeout> | undefined;
  let left = false;
  // Only the answer to the newest question counts.
  let latest = 0;
  /** How often folders have changed. The consents for them are asked for again then. */
  let changes = $state(0);

  /** Libraries that somebody else manages, and that have folders of this person */
  const guests = $derived(auth.memberships.filter(({ role, library_id }) =>
    role === 'contributor' && sources?.some((source) => source.yours && source.library_id === library_id)));

  onMount(() => {
    void refresh();
    if (nextcloudEnabled) listConnectors().then((answer) => { connectors = answer.connectors; }, () => {});
    if (administrator) {
      listConfiguredLocalRoots().then((answer) => { roots = answer.roots; }, () => {});
    }
    return () => {
      left = true;
      clearTimeout(timer);
    };
  });

  async function refresh() {
    clearTimeout(timer);
    const turn = ++latest;
    try {
      if (document.visibilityState !== 'hidden') {
        const answer = (await listSources()).sources;
        if (turn !== latest) return;
        sources = answer;
        problem = '';
      }
    } catch {
      if (turn !== latest) return;
      if (!sources) problem = t.sources.loadProblem;
    }
    if (left) return;
    const busy = sources?.some(({ status }) => status.checking || status.waiting > 0 || !(status.checked_at || status.unavailable));
    timer = setTimeout(refresh, busy ? 2_500 : 15_000);
  }

  function changed() {
    changes += 1;
    void refresh();
  }

  const permissionsFor = (source: SourceBinding) =>
    sourcePermissions({
      kind: source.kind,
      membershipRole: auth.memberships.find(({ library_id }) => library_id === source.library_id)?.role,
      systemRole: auth.user.system_role,
      connectorOwned: source.kind === 'local_readonly' || connectors.some((account) => account.id === source.connector_account_id)
    });

  function added(source: SourceBinding) {
    sources = [source, ...(sources ?? []).filter((one) => one.id !== source.id)];
    problem = '';
    adding = false;
    changed();
  }
</script>

<div class="settings-card">
  <header>
    <p>{t.sources.help}</p>
    {#if mayAdd && origins.length > 0 && !adding}<button class="primary-action" type="button" onclick={() => (adding = true)}>{t.sources.add}</button>{/if}
  </header>

  {#if mayAdd && origins.length === 0 && sources}
    <p class="hint">
      {#if nextcloudEnabled}{t.sources.connectFirst} <a href="/settings/account">{t.sources.toAccount}</a>{/if}
      {#if administrator}{t.sources.serverHelp}{/if}
      {#if !nextcloudEnabled && !administrator}{t.sources.askAdministrator}{/if}
    </p>
  {/if}

  {#if adding && origins.length > 0}
    <div class="new"><AddFolder {auth} {origins} onadded={added} oncancel={() => (adding = false)} /></div>
  {/if}

  {#if problem}
    <p class="form-message error" role="alert">{problem}</p>
  {:else if !sources}
    <p class="hint" role="status">{t.common.loading}</p>
  {:else if sources.length === 0}
    {#if !adding}<p class="hint">{t.sources.none}</p>{/if}
  {:else}
    <ul>
      {#each sources as source (source.id)}
        <PhotoFolder
          {source}
          permissions={permissionsFor(source)}
          accounts={nextcloudEnabled ? connectors : undefined}
          {roots}
          csrfToken={auth.csrf_token}
          severalLibraries={auth.memberships.length > 1}
          onchanged={changed}
          onremoved={() => { sources = (sources ?? []).filter((one) => one.id !== source.id); changed(); }}
        />
      {/each}
    </ul>
  {/if}
</div>
{#each guests as membership (membership.library_id)}
  <Consents {membership} own version={changes} />
{/each}

<style>
  header {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 14px 24px;
  }

  header p {
    flex: 1 1 280px;
  }

  .hint {
    color: var(--quiet);
  }

  .new {
    padding: 20px;
    border-radius: 10px;
    background: var(--panel);
  }

  ul {
    margin: 0;
    padding: 0;
    list-style: none;
  }
</style>
