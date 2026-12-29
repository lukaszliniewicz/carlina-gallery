<script lang="ts">
  import { onMount, tick, untrack } from 'svelte';
  import { APIError, listConnectors, type AuthenticatedSession, type ConnectorAccount } from './auth';
  import { choiceFrom, definitionOf, everything, isSame, mostRules, ruleProblem, rulesFrom, type Rules } from './folder-choice';
  import FolderPicker from './FolderPicker.svelte';
  import LeaveOut from './LeaveOut.svelte';
  import PhotoFolder from './PhotoFolder.svelte';
  import Consents from './settings/Consents.svelte';
  import { createSource, listConfiguredLocalRoots, listSources, sourcePermissions, type LocalSourceRoot, type SourceBinding } from './sources';
  import { t } from './text';

  let { auth, nextcloudEnabled, onfirst }: {
    auth: AuthenticatedSession;
    nextcloudEnabled: boolean;
    /** Somebody comes from an empty gallery to choose its first folder, and has done so. */
    onfirst?: () => void;
  } = $props();

  let sources = $state<SourceBinding[] | null>(null);
  let connectors = $state<ConnectorAccount[]>([]);
  let roots = $state<LocalSourceRoot[]>([]);
  let problem = $state('');
  let adding = $state(untrack(() => !!onfirst));
  let saving = $state(false);
  let saveProblem = $state('');

  /** Where the new folder is: "account" or "server", and which one. */
  let origin = $state('');
  let libraryID = $state('');
  /** The folder that is open in the list, once it is there. */
  let path = $state('');
  /** Where the list of folders begins after somebody has looked into the chosen one. */
  let begin = $state('');
  /** What of the chosen folder comes in, once somebody wants to leave something out. */
  let rules = $state.raw<Rules>();
  let form = $state<HTMLFormElement>();

  const id = $props.id();
  const administrator = $derived(auth.user.system_role === 'admin');
  const origins = $derived([
    ...connectors.map((account) => ({ key: `account ${account.id}`, name: t.sources.inNextcloud(account.display_name || account.login_name) })),
    ...roots.map((root) => ({ key: `server ${root.id}`, name: t.sources.onServer(root.label) }))
  ]);
  const chosen = $derived(origins.some(({ key }) => key === origin) ? origin : (origins[0]?.key ?? ''));
  const onServer = $derived(chosen.startsWith('server '));
  const chosenID = $derived(chosen.slice(chosen.indexOf(' ') + 1));
  const where = $derived(onServer ? { server: chosenID } : { account: chosenID });
  const libraries = $derived(auth.memberships.filter(({ role }) => role === 'owner' || role === 'manager' || (role === 'contributor' && !onServer)));
  const chosenLibrary = $derived(libraries.some(({ library_id }) => library_id === libraryID) ? libraryID : (libraries[0]?.library_id ?? ''));
  const mayAdd = $derived(auth.memberships.some(({ role }) => role !== 'viewer'));

  const place = $derived(path === '/' ? (origins.find(({ key }) => key === chosen)?.name ?? '') : path.slice(path.lastIndexOf('/') + 1));
  const choice = $derived(rules && choiceFrom(rules));
  const empty = $derived(!!choice && !choice.all && ![...choice.folders.values()].some(Boolean));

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

  function startAgain(from = '') {
    begin = from;
    rules = undefined;
    saveProblem = '';
  }

  async function leaveOut(wanted: boolean) {
    startAgain(path);
    if (wanted) rules = rulesFrom(everything);
    await tick();
    // The list of folders is still on its way, but the way up to all of them is there.
    form?.querySelector<HTMLElement>(wanted ? '.tree input' : '.walk button')?.focus();
  }

  async function add(event: SubmitEvent) {
    event.preventDefault();
    if (saving || !path || !chosenLibrary || empty) return;
    if (rules && rules.rules.length > mostRules) {
      saveProblem = t.folderChoice.tooManyFolders;
      return;
    }
    const selection = rules && !isSame(rules, rulesFrom(everything)) ? definitionOf(rules) : undefined;
    saving = true;
    saveProblem = '';
    try {
      const result = await createSource(
        onServer
          ? { kind: 'local_readonly', library_id: chosenLibrary, root_id: chosenID, root_path: path, selection }
          : { kind: 'nextcloud_dav', library_id: chosenLibrary, connector_account_id: chosenID, root_path: path, selection },
        auth.csrf_token
      );
      if (left) return;
      const source = result.grant ?? result.binding;
      sources = [source, ...(sources ?? []).filter((one) => one.id !== source.id)];
      problem = '';
      adding = false;
      startAgain();
      if (onfirst) onfirst();
      else changed();
    } catch (error) {
      saveProblem = ruleProblem(error) ?? ((error instanceof APIError && t.sources.problems[error.code]) || t.sources.addProblem);
    } finally {
      saving = false;
    }
  }
</script>

<div class="settings-card">
  <header>
    <p>{t.sources.help}</p>
    {#if mayAdd && origins.length > 0 && !adding}<button class="primary-action" type="button" onclick={() => { adding = true; origin = chosen; }}>{t.sources.add}</button>{/if}
  </header>

  {#if mayAdd && origins.length === 0 && sources}
    <p class="hint">
      {#if nextcloudEnabled}{t.sources.connectFirst} <a href="/settings/account">{t.sources.toAccount}</a>{/if}
      {#if administrator}{t.sources.serverHelp}{/if}
      {#if !nextcloudEnabled && !administrator}{t.sources.askAdministrator}{/if}
    </p>
  {/if}

  {#if adding && origins.length > 0}
    <form class="settings-form" bind:this={form} onsubmit={add} aria-label={t.sources.add}>
      <fieldset disabled={saving}>
        {#if origins.length > 1}
          <div class="field">
            <label for={`${id}-origin`}>{t.sources.where}</label>
            <select id={`${id}-origin`} value={chosen} onchange={(event) => { origin = event.currentTarget.value; startAgain(); }}>
              {#each origins as entry (entry.key)}<option value={entry.key}>{entry.name}</option>{/each}
            </select>
          </div>
        {/if}
        {#if rules}
          <div class="folders">
            <p class="hint">{t.folderChoice.help.gallery}</p>
            <LeaveOut origin={where} root={path} name={place} csrfToken={auth.csrf_token} bind:rules={() => rules!, (next) => { rules = next; }} disabled={saving} />
            <button class="text-action" type="button" onclick={() => leaveOut(false)}>{t.sources.another}</button>
          </div>
        {:else}
          <div class="folders">
            <FolderPicker origin={where} start={begin || (onServer ? '/' : '/Photos')} csrfToken={auth.csrf_token} bind:path />
            <p class="hint everything">{t.sources.everything} <button class="text-action" type="button" disabled={!path} onclick={() => leaveOut(true)}>{t.sources.leaveOut}</button></p>
          </div>
        {/if}
        {#if libraries.length > 1}
          <div class="field">
            <label for={`${id}-library`}>{t.sources.whose}</label>
            <select id={`${id}-library`} value={chosenLibrary} onchange={(event) => { libraryID = event.currentTarget.value; }}>
              {#each libraries as membership (membership.library_id)}<option value={membership.library_id}>{membership.library_name}</option>{/each}
            </select>
          </div>
        {/if}
        <div class="actions">
          <button class="primary-action" type="submit" disabled={!path || !chosenLibrary || empty}>{rules ? t.sources.addTicked : path && path !== '/' ? t.sources.addThis(place) : t.sources.addAll}</button>
          <button class="quiet-action" type="button" onclick={() => { adding = false; startAgain(); }}>{t.common.cancel}</button>
        </div>
      </fieldset>
      {#if saveProblem}<p class="form-message error" role="alert">{saveProblem}</p>{/if}
    </form>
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

  .folders {
    display: grid;
    gap: 10px;
    justify-items: start;
  }

  .folders > button {
    min-height: 44px;
  }

  .folders > :global(.picker),
  .folders > :global(.tree) {
    width: 100%;
  }

  form {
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
