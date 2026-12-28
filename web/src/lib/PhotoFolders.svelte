<script lang="ts">
  import { onMount, untrack } from 'svelte';
  import { APIError, type AuthenticatedSession, type ConnectorAccount } from './auth';
  import ConfiguredLocalDirectoryPicker from './ConfiguredLocalDirectoryPicker.svelte';
  import NextcloudDirectoryPicker from './NextcloudDirectoryPicker.svelte';
  import PhotoFolder from './PhotoFolder.svelte';
  import { createSource, listConfiguredLocalRoots, listSources, sourcePermissions, type LocalSourceRoot, type SourceBinding } from './sources';

  let { auth, connectors, nextcloudEnabled }: {
    auth: AuthenticatedSession;
    connectors: ConnectorAccount[];
    nextcloudEnabled: boolean;
  } = $props();

  let sources = $state<SourceBinding[] | null>(null);
  let roots = $state<LocalSourceRoot[]>([]);
  let problem = $state('');
  let adding = $state(false);
  let saving = $state(false);
  let saveProblem = $state('');

  /** Where the new folder is: "account" or "server", and which one. */
  let origin = $state('');
  let libraryID = $state('');
  let nextcloudPath = $state('/Photos');
  let serverPath = $state('/');

  const id = $props.id();
  const administrator = $derived(auth.user.system_role === 'admin');
  const origins = $derived([
    ...connectors.map((account) => ({ key: `account ${account.id}`, name: `Nextcloud, ${account.display_name || account.login_name}` })),
    ...roots.map((root) => ({ key: `server ${root.id}`, name: `This server, ${root.label}` }))
  ]);
  const chosen = $derived(origins.some(({ key }) => key === origin) ? origin : (origins[0]?.key ?? ''));
  const onServer = $derived(chosen.startsWith('server '));
  const chosenID = $derived(chosen.slice(chosen.indexOf(' ') + 1));
  const chosenName = $derived(origins.find(({ key }) => key === chosen)?.name ?? '');
  const libraries = $derived(auth.memberships.filter(({ role }) => role === 'owner' || role === 'manager' || (role === 'contributor' && !onServer)));
  const chosenLibrary = $derived(libraries.some(({ library_id }) => library_id === libraryID) ? libraryID : (libraries[0]?.library_id ?? ''));
  const mayAdd = $derived(auth.memberships.some(({ role }) => role !== 'viewer'));

  let timer: ReturnType<typeof setTimeout> | undefined;
  let left = false;
  // An answer that was under way when something changed is out of date.
  let changes = 0;

  // An account brings its folders, and takes them along.
  $effect(() => {
    void connectors.length;
    untrack(changed);
  });

  onMount(() => {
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
    try {
      if (document.visibilityState !== 'hidden') {
        const before = changes;
        const answer = (await listSources()).sources;
        if (before === changes) sources = answer;
        problem = '';
      }
    } catch {
      if (!sources) problem = 'The folders could not be loaded. Reload the page to try again.';
    }
    if (left) return;
    clearTimeout(timer);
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

  async function add(event: SubmitEvent) {
    event.preventDefault();
    if (saving || !chosen || !chosenLibrary) return;
    saving = true;
    saveProblem = '';
    try {
      const result = await createSource(
        onServer
          ? { kind: 'local_readonly', library_id: chosenLibrary, root_id: chosenID, root_path: serverPath }
          : { kind: 'nextcloud_dav', library_id: chosenLibrary, connector_account_id: chosenID, root_path: nextcloudPath },
        auth.csrf_token
      );
      const source = { ...(result.grant ?? result.binding), yours: true };
      sources = [source, ...(sources ?? []).filter((one) => one.id !== source.id)];
      adding = false;
      changed();
    } catch (error) {
      const texts: Record<string, string> = {
        source_conflict: 'This folder, or one above or below it, is already in the gallery.',
        source_forbidden: 'You may not add this folder to the library.',
        source_not_found: 'The folder was not found.',
        invalid_source_input: 'This is not a folder that Carlina can use. Choose it from the list.'
      };
      saveProblem = (error instanceof APIError && texts[error.code]) || 'The folder could not be added. Try again.';
    } finally {
      saving = false;
    }
  }
</script>

<article id="source-settings" class="settings-card" tabindex="-1" aria-labelledby={`${id}-title`}>
  <header>
    <div>
      <h2 id={`${id}-title`}>Folders with photos</h2>
      <p>Carlina shows the photos in these folders and looks for new ones by itself.</p>
    </div>
    {#if mayAdd && origins.length > 0 && !adding}<button class="primary-action" type="button" onclick={() => { adding = true; }}>Add a folder</button>{/if}
  </header>

  {#if mayAdd && origins.length === 0 && sources}
    <p class="hint">
      {#if nextcloudEnabled}To add a folder, connect your Nextcloud account first.{/if}
      {#if administrator}Folders on this server have to be entered in compose.yaml before you can choose them here.{/if}
      {#if !nextcloudEnabled && !administrator}An administrator can add folders.{/if}
    </p>
  {/if}

  {#if adding}
    <form class="settings-form" onsubmit={add} aria-label="Add a folder">
      <fieldset disabled={saving}>
        {#if origins.length > 1}
          <div class="field">
            <label for={`${id}-origin`}>Where are the photos?</label>
            <select id={`${id}-origin`} value={chosen} onchange={(event) => { origin = event.currentTarget.value; }}>
              {#each origins as entry (entry.key)}<option value={entry.key}>{entry.name}</option>{/each}
            </select>
          </div>
        {/if}
        {#if onServer}
          <ConfiguredLocalDirectoryPicker rootID={chosenID} rootLabel={chosenName} csrfToken={auth.csrf_token} bind:path={serverPath} disabled={saving} />
        {:else}
          <NextcloudDirectoryPicker connectorID={chosenID} connectorLabel={chosenName} csrfToken={auth.csrf_token} bind:path={nextcloudPath} disabled={saving} />
        {/if}
        {#if libraries.length > 1}
          <div class="field">
            <label for={`${id}-library`}>Which library do they belong to?</label>
            <select id={`${id}-library`} value={chosenLibrary} onchange={(event) => { libraryID = event.currentTarget.value; }}>
              {#each libraries as membership (membership.library_id)}<option value={membership.library_id}>{membership.library_name}</option>{/each}
            </select>
          </div>
        {/if}
        <div class="actions">
          <button class="primary-action" type="submit" disabled={!chosenLibrary}>Add</button>
          <button class="quiet-action" type="button" onclick={() => { adding = false; saveProblem = ''; }}>Cancel</button>
        </div>
      </fieldset>
      {#if saveProblem}<p class="form-message error" role="alert">{saveProblem}</p>{/if}
    </form>
  {/if}

  {#if problem}
    <p class="form-message error" role="alert">{problem}</p>
  {:else if !sources}
    <p class="hint" role="status">Loading…</p>
  {:else if sources.length === 0}
    <p class="hint">There are no folders yet.</p>
  {:else}
    <ul>
      {#each sources as source (source.id)}
        <PhotoFolder
          {source}
          permissions={permissionsFor(source)}
          csrfToken={auth.csrf_token}
          severalLibraries={auth.memberships.length > 1}
          onchanged={changed}
          onremoved={() => { sources = (sources ?? []).filter((one) => one.id !== source.id); changed(); }}
        />
      {/each}
    </ul>
  {/if}
</article>

<style>
  header {
    display: flex;
    flex-wrap: wrap;
    gap: 14px 24px;
    align-items: start;
    justify-content: space-between;
    margin-bottom: 20px;
  }

  h2 {
    margin: 0 0 6px;
  }

  header p,
  .hint {
    max-width: 60ch;
    margin: 0;
    color: var(--ink-soft);
    font-size: 14px;
    line-height: 1.5;
  }

  .hint {
    padding-top: 4px;
  }

  form {
    margin-bottom: 24px;
    padding: 18px;
    border-radius: 8px;
    background: var(--paper-deep);
  }

  ul {
    margin: 0;
    padding: 0;
    list-style: none;
  }
</style>
