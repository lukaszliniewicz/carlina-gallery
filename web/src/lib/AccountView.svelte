<script lang="ts">
  import { onMount } from 'svelte';
  import {
    APIError,
    disconnectNextcloud,
    listConnectors,
    type AuthenticatedSession,
    type ConnectorAccount
  } from './auth';
  import {
    createSource,
    listConfiguredLocalRoots,
    listSourceObjects,
    listSources,
    removeSource,
    requestSourceMaterialization,
    scanSource,
    sourcePermissions,
    type LocalSourceRoot,
    type SourceBinding,
    type SourceObject
  } from './sources';
  import PhotoOptionsMenu from './PhotoOptionsMenu.svelte';
  import NextcloudFlowAction from './NextcloudFlowAction.svelte';
  import NextcloudDirectoryPicker from './NextcloudDirectoryPicker.svelte';
  import ConfiguredLocalDirectoryPicker from './ConfiguredLocalDirectoryPicker.svelte';
  import CaptureTimezoneSettings from './CaptureTimezoneSettings.svelte';
  import CaptureDateCandidateBackfill from './CaptureDateCandidateBackfill.svelte';
  import SourceConfigurationEditor from './SourceConfigurationEditor.svelte';
  import TaxonomyCard from './TaxonomyCard.svelte';
  import LibrarySemanticSearch from './LibrarySemanticSearch.svelte';
  let {
    auth,
    nextcloudEnabled = false,
    sourceEnabled = false,
    captureTimezoneEnabled = false,
    captureDateCandidateBackfillEnabled = false,
    semanticSearchEnabled = false,
    onopenproviders,
    taxonomyTagsEnabled = false,
    taxonomyAdminLibraryIDs = []
  }: {
    auth: AuthenticatedSession;
    nextcloudEnabled?: boolean;
    sourceEnabled?: boolean;
    captureTimezoneEnabled?: boolean;
    captureDateCandidateBackfillEnabled?: boolean;
    semanticSearchEnabled?: boolean;
    onopenproviders?: () => void;
    taxonomyTagsEnabled?: boolean;
    taxonomyAdminLibraryIDs?: string[];
  } = $props();

  let connectors = $state<ConnectorAccount[]>([]);
  let loadingConnectors = $state(false);
  let connectorMessage = $state('');
  let disconnectingID = $state('');
  let confirmingID = $state('');
  let sources = $state<SourceBinding[]>([]);
  let loadingSources = $state(false);
  let sourceMessage = $state('');
  let sourceError = $state('');
  let sourceConnectorID = $state('');
  let sourceLibraryID = $state('');
  let sourceRootPath = $state('/Photos');
  let localRoots = $state<LocalSourceRoot[]>([]);
  let loadingLocalRoots = $state(false);
  let sourceLocalRootID = $state('');
  let sourceLocalRootPath = $state('/');
  let sourceLocalLibraryID = $state('');
  let savingSource = $state(false);
  let scanningSourceID = $state('');
  let removingSourceID = $state('');
  let expandedSourceID = $state('');
  let loadingObjectsID = $state('');
  let preparingObjectID = $state('');
  let sourceObjects = $state<Record<string, SourceObject[]>>({});
  let sourceRefreshTimer: ReturnType<typeof setTimeout> | undefined;
  let sourceRefreshAttempts = 0;
  let disposed = false;

  const materializableMediaTypes = new Set([
    'image/avif',
    'image/heic',
    'image/heif',
    'image/jpeg',
    'image/jxl',
    'image/png',
    'image/webp',
    'image/x-carlina-arw',
    'image/x-carlina-cr2',
    'image/x-carlina-cr3',
    'image/x-carlina-dng',
    'image/x-carlina-nef',
    'image/x-carlina-orf',
    'image/x-carlina-raf',
    'image/x-carlina-rw2'
  ]);

  const contributingMemberships = $derived(
    auth.memberships.filter(
      (membership) =>
        membership.role === 'owner' || membership.role === 'manager' || membership.role === 'contributor'
    )
  );
  const sourceConnectorLabel = $derived(
    connectors.find((connector) => connector.id === sourceConnectorID)?.display_name ||
      connectors.find((connector) => connector.id === sourceConnectorID)?.login_name ||
      'Connected Nextcloud account'
  );
  const sourceLocalRootLabel = $derived(
    localRoots.find((root) => root.id === sourceLocalRootID)?.label || 'Configured local root'
  );
  const sourceManagementMemberships = $derived(
    auth.memberships.filter((membership) => membership.role === 'owner' || membership.role === 'manager')
  );
  const ownerMemberships = $derived(auth.memberships.filter((membership) => membership.role === 'owner'));

  const formatDate = (value: string) =>
    new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(
      new Date(value)
    );

  const formatBytes = (value?: number) => {
    if (value === undefined || value < 0) return 'Unknown size';
    if (value < 1024) return `${value} B`;
    const units = ['KiB', 'MiB', 'GiB', 'TiB'];
    let amount = value / 1024;
    let unit = 0;
    while (amount >= 1024 && unit < units.length - 1) {
      amount /= 1024;
      unit += 1;
    }
    return `${amount >= 10 ? amount.toFixed(0) : amount.toFixed(1)} ${units[unit]}`;
  };

  const automaticRefreshStatus = (source: SourceBinding) => {
    if (source.reconcile_job_state === 'queued') return 'Automatic refresh queued';
    if (source.reconcile_job_state === 'running') return 'Automatic refresh in progress';
    if (source.reconcile_job_state === 'dead' || source.reconcile_job_state === 'cancelled') {
      return `Automatic refresh retries after ${formatDate(source.next_reconcile_at)}`;
    }
    if (new Date(source.next_reconcile_at).getTime() <= Date.now()) return 'Automatic refresh due';
    return `Next automatic refresh ${formatDate(source.next_reconcile_at)}`;
  };

  const canMaterialize = (object: SourceObject) =>
    Boolean(
      object.etag &&
        object.content_length &&
        object.content_length > 0 &&
        object.media_type &&
        materializableMediaTypes.has(object.media_type)
    );

  const permissionsFor = (source: SourceBinding) => {
    const role = auth.memberships.find((membership) => membership.library_id === source.library_id)?.role;
    return sourcePermissions({
      kind: source.kind,
      membershipRole: role,
      systemRole: auth.user.system_role,
      runtimeAvailable: source.runtime_available,
      state: source.state,
      connectorOwned:
        source.kind === 'local_readonly' ||
        connectors.some((connector) => connector.id === source.connector_account_id)
    });
  };

  const sourceRootLabel = (source: SourceBinding) =>
    source.kind === 'local_readonly' ? source.root_label || 'Configured local root' : source.root_path;

  const sourceProviderLabel = (source: SourceBinding) =>
    source.kind === 'local_readonly' ? 'Read-only local' : 'Nextcloud DAV';

  const sourceDescription = (source: SourceBinding) =>
    source.kind === 'local_readonly'
      ? `${source.library_name} · operator-configured root`
      : `${source.library_name} · ${source.connector_display_name}`;

  const originalURL = (sourceID: string, objectID: string) =>
    `/api/v1/sources/${encodeURIComponent(sourceID)}/objects/${encodeURIComponent(objectID)}/original`;

  onMount(() => {
    if (nextcloudEnabled) void loadConnectors();
    if (sourceEnabled) void loadSources();
    if (sourceEnabled && auth.user.system_role === 'admin') void loadLocalRoots();
    return () => {
      disposed = true;
      if (sourceRefreshTimer) clearTimeout(sourceRefreshTimer);
    };
  });

  async function loadConnectors() {
    loadingConnectors = true;
    connectorMessage = '';
    try {
      connectors = (await listConnectors()).connectors;
      if (!sourceConnectorID && connectors.length > 0) sourceConnectorID = connectors[0].id;
      if (!sourceLibraryID && contributingMemberships.length > 0) {
        sourceLibraryID = contributingMemberships[0].library_id;
      }
    } catch {
      connectorMessage = 'Connected accounts could not be loaded.';
    } finally {
      loadingConnectors = false;
    }
  }

  function linked(result: { connector?: ConnectorAccount }) {
    if (!result.connector) {
      connectorMessage = 'Nextcloud authorization completed without an account record.';
      return;
    }
    connectors = [result.connector, ...connectors.filter((item) => item.id !== result.connector!.id)];
    if (!sourceConnectorID) sourceConnectorID = result.connector.id;
    connectorMessage = `${result.connector.display_name || result.connector.login_name} is connected.`;
  }

  async function disconnect(connector: ConnectorAccount) {
    if (disconnectingID) return;
    if (confirmingID !== connector.id) {
      confirmingID = connector.id;
      return;
    }
    disconnectingID = connector.id;
    connectorMessage = '';
    try {
      const result = await disconnectNextcloud(connector.id, auth.csrf_token);
      connectors = connectors.filter((item) => item.id !== connector.id);
      sources = sources.filter(
        (item) => item.kind !== 'nextcloud_dav' || item.connector_account_id !== connector.id
      );
      confirmingID = '';
      connectorMessage = result.remote_cleanup_pending
        ? 'Carlina access is closed. Nextcloud token removal will retry automatically.'
        : 'Nextcloud was disconnected and its app password was removed.';
    } catch (error) {
      connectorMessage =
        error instanceof APIError && error.status === 401
          ? 'Your Carlina session expired. Sign in again before disconnecting Nextcloud.'
          : 'Nextcloud could not be disconnected.';
    } finally {
      disconnectingID = '';
    }
  }

  function scheduleSourceRefresh() {
    if (sourceRefreshTimer) clearTimeout(sourceRefreshTimer);
    sourceRefreshTimer = undefined;
    if (disposed || sourceError || sourceRefreshAttempts >= 60 ||
      !sources.some((source) => !source.latest_scan || source.latest_scan.state === 'running')) return;
    sourceRefreshAttempts += 1;
    sourceRefreshTimer = setTimeout(() => void loadSources(), 2_000);
  }

  async function loadSources() {
    if (loadingSources || disposed) return;
    loadingSources = true;
    sourceError = '';
    try {
      sources = (await listSources()).sources;
    } catch {
      sourceError = 'Sources could not be loaded.';
    } finally {
      loadingSources = false;
      scheduleSourceRefresh();
    }
  }

  async function loadLocalRoots() {
    if (auth.user.system_role !== 'admin') return;
    loadingLocalRoots = true;
    sourceError = '';
    try {
      localRoots = (await listConfiguredLocalRoots()).roots;
      if (!sourceLocalRootID && localRoots.length > 0) sourceLocalRootID = localRoots[0].id;
      if (!sourceLocalLibraryID && sourceManagementMemberships.length > 0) {
        sourceLocalLibraryID = sourceManagementMemberships[0].library_id;
      }
    } catch {
      sourceError = 'Configured local source roots could not be loaded.';
    } finally {
      loadingLocalRoots = false;
    }
  }

  function addOrReplaceSource(source: SourceBinding) {
    sources = [source, ...sources.filter((item) => item.id !== source.id)];
    sourceRefreshAttempts = 0;
    scheduleSourceRefresh();
  }

  async function addDAVSource(event: SubmitEvent) {
    event.preventDefault();
    const membershipRole = auth.memberships.find(
      (membership) => membership.library_id === sourceLibraryID
    )?.role;
    if (
      savingSource ||
      !sourceConnectorID ||
      !sourceLibraryID ||
      !sourcePermissions({ kind: 'nextcloud_dav', membershipRole, systemRole: auth.user.system_role }).canCreate
    ) {
      return;
    }
    savingSource = true;
    sourceMessage = '';
    sourceError = '';
    try {
      const result = await createSource(
        {
          kind: 'nextcloud_dav',
          connector_account_id: sourceConnectorID,
          library_id: sourceLibraryID,
          root_path: sourceRootPath
        },
        auth.csrf_token
      );
      if (!result.grant) throw new Error('source response did not include a DAV binding');
      addOrReplaceSource(result.grant);
      sourceRootPath = '/Photos';
      sourceMessage = result.created
        ? 'Folder added. Discovery and import will start automatically.'
        : 'That Nextcloud source was already authorized.';
    } catch (error) {
      sourceError =
        error instanceof APIError && error.code === 'source_conflict'
          ? 'That folder overlaps another active source for this account and library.'
          : error instanceof APIError && error.code === 'source_forbidden'
            ? 'Your current library role or connector cannot authorize this source.'
            : error instanceof APIError && error.code === 'invalid_source_input'
              ? 'Enter an absolute Nextcloud path such as /Photos.'
              : 'The Nextcloud source could not be authorized.';
    } finally {
      savingSource = false;
    }
  }

  async function addLocalSource(event: SubmitEvent) {
    event.preventDefault();
    const membershipRole = auth.memberships.find(
      (membership) => membership.library_id === sourceLocalLibraryID
    )?.role;
    if (
      savingSource ||
      !sourceLocalRootID ||
      !sourceLocalLibraryID ||
      !sourcePermissions({
        kind: 'local_readonly',
        membershipRole,
        systemRole: auth.user.system_role
      }).canCreate
    ) {
      return;
    }
    savingSource = true;
    sourceMessage = '';
    sourceError = '';
    try {
      const result = await createSource(
        {
          kind: 'local_readonly',
          library_id: sourceLocalLibraryID,
          root_id: sourceLocalRootID,
          root_path: sourceLocalRootPath
        },
        auth.csrf_token
      );
      if (!result.binding) throw new Error('source response did not include a local binding');
      addOrReplaceSource(result.binding);
      sourceMessage = result.created
        ? 'Local folder added. Discovery and import will start automatically.'
        : 'That local source was already authorized.';
      sourceLocalRootPath = '/';
    } catch (error) {
      sourceError =
        error instanceof APIError && error.code === 'source_conflict'
          ? 'That configured local root conflicts with the current source binding.'
          : error instanceof APIError && error.code === 'source_not_found'
            ? 'The selected local root is no longer configured.'
          : error instanceof APIError && error.code === 'source_forbidden'
              ? 'A system administrator with an owner or manager role is required for that local source.'
              : error instanceof APIError && error.code === 'invalid_source_input'
                ? 'Choose a canonical folder within the configured root.'
              : 'The local source could not be authorized.';
    } finally {
      savingSource = false;
    }
  }

  async function discover(source: SourceBinding) {
    if (scanningSourceID || !permissionsFor(source).canScan) return;
    scanningSourceID = source.id;
    sourceMessage = '';
    sourceError = '';
    try {
      const scan = await scanSource(source.id, auth.csrf_token);
      sources = sources.map((item) => (item.id === source.id ? { ...item, latest_scan: scan } : item));
      sourceMessage =
        scan.state === 'completed'
          ? `Discovery completed after ${scan.directories_processed} folders.`
          : `Discovery checkpoint saved; ${scan.pending_directories} folders remain. Continue when ready.`;
      sourceRefreshAttempts = 0;
      scheduleSourceRefresh();
      if (scan.state === 'completed') await loadSources();
      const currentSource = sources.find((item) => item.id === source.id);
      if (expandedSourceID === source.id && currentSource) await refreshSourceObjects(currentSource);
    } catch (error) {
      sourceError =
        error instanceof APIError && error.code === 'source_scan_busy'
          ? 'Another discovery request is already working on this source.'
          : error instanceof APIError && error.code === 'source_remote_failed'
            ? 'The configured source could not be reached or is no longer accessible.'
            : 'Source discovery could not continue.';
      await loadSources();
    } finally {
      scanningSourceID = '';
    }
  }

  async function revokeSource(source: SourceBinding) {
    if (
      removingSourceID ||
      !permissionsFor(source).canRevoke ||
      !confirm(`Stop using ${sourceRootLabel(source)} in ${source.library_name}? Discovered access will be removed immediately.`)
    ) {
      return;
    }
    removingSourceID = source.id;
    sourceMessage = '';
    sourceError = '';
    try {
      await removeSource(source.id, auth.csrf_token);
      sources = sources.filter((item) => item.id !== source.id);
      const remaining = { ...sourceObjects };
      delete remaining[source.id];
      sourceObjects = remaining;
      if (expandedSourceID === source.id) expandedSourceID = '';
      sourceMessage = 'The source and its discovered access were removed.';
    } catch {
      sourceError = 'The source could not be removed.';
    } finally {
      removingSourceID = '';
    }
  }

  async function toggleSourceObjects(source: SourceBinding) {
    if (!permissionsFor(source).canBrowse) return;
    if (expandedSourceID === source.id) {
      expandedSourceID = '';
      return;
    }
    expandedSourceID = source.id;
    if (!(source.id in sourceObjects)) await refreshSourceObjects(source);
  }

  async function refreshSourceObjects(source: SourceBinding) {
    if (loadingObjectsID || !permissionsFor(source).canBrowse) return;
    loadingObjectsID = source.id;
    sourceError = '';
    try {
      sourceObjects = {
        ...sourceObjects,
        [source.id]: (await listSourceObjects(source.id, 500)).objects
      };
    } catch {
      sourceError = `Discovered files from ${sourceRootLabel(source)} could not be loaded.`;
    } finally {
      loadingObjectsID = '';
    }
  }

  async function prepareObject(source: SourceBinding, object: SourceObject) {
    if (preparingObjectID || !permissionsFor(source).canMaterialize || !canMaterialize(object)) return;
    preparingObjectID = object.id;
    sourceMessage = '';
    sourceError = '';
    try {
      const result = await requestSourceMaterialization(
        source.id,
        object.id,
        auth.csrf_token
      );
      sourceObjects = {
        ...sourceObjects,
        [source.id]: (sourceObjects[source.id] || []).map((item) =>
          item.id === object.id ? { ...item, materialization: result.materialization } : item
        )
      };
      sourceMessage =
        result.materialization.state === 'cached'
          ? `${object.name} is already cached for catalog inspection.`
          : result.requeued
            ? `${object.name} was queued again for preparation.`
            : result.created
              ? `${object.name} was queued for preparation.`
              : `${object.name} is already queued for preparation.`;
    } catch (error) {
      sourceError =
        error instanceof APIError && error.code === 'source_conflict'
          ? `${object.name} does not currently have a stable image version to prepare.`
          : error instanceof APIError && error.code === 'source_not_found'
            ? `${object.name} is no longer available from this source.`
            : `${object.name} could not be queued for preparation.`;
    } finally {
      preparingObjectID = '';
    }
  }
</script>

<section class="settings-view" aria-labelledby="account-title">
  <header class="settings-heading">
    <div><span class="eyebrow">Identity and access</span><h1 id="account-title">Your account</h1></div>
  </header>
  <div class="settings-grid">
    <article class="settings-card">
      <span class="eyebrow">Profile</span>
      <h2>{auth.user.display_name}</h2>
      <dl>
        <div><dt>Username</dt><dd>{auth.user.username ?? 'External identity'}</dd></div>
        {#if auth.user.email}<div><dt>Email</dt><dd>{auth.user.email}</dd></div>{/if}
        <div><dt>System role</dt><dd class="capitalize">{auth.user.system_role}</dd></div>
      </dl>
    </article>
    <article class="settings-card">
      <span class="eyebrow">Browser session</span>
      <h2>Current device</h2>
      <dl>
        <div><dt>Signed in</dt><dd>{formatDate(auth.session.created_at)}</dd></div>
        <div><dt>Absolute expiry</dt><dd>{formatDate(auth.session.absolute_expires_at)}</dd></div>
      </dl>
      <p class="settings-note">Activity extends the idle timeout, never the absolute expiry.</p>
    </article>
  </div>
  <article class="settings-card membership-card">
    <header class="membership-heading">
      <span class="eyebrow">Libraries</span>
      <h2>Your access</h2>
    </header>
    {#if auth.memberships.length === 0}
      <p class="settings-note">No library has been assigned to this account yet.</p>
    {:else}
      <ul class="membership-list">
        {#each auth.memberships as membership (membership.library_id)}
          <li>
            <div><strong>{membership.library_name}</strong><span>{membership.library_key}</span></div>
            <div><span class="role-chip">{membership.role}</span><span>{membership.location_precision} locations</span></div>
          </li>
        {/each}
      </ul>
    {/if}
  </article>
  {#if semanticSearchEnabled}
    {#each auth.memberships as membership (membership.library_id)}
      <LibrarySemanticSearch
        {auth}
        {membership}
        enabled={semanticSearchEnabled}
        {onopenproviders}
      />
    {/each}
  {/if}
  {#if captureTimezoneEnabled}
    {#each ownerMemberships as membership (membership.library_id)}
      <CaptureTimezoneSettings {membership} csrfToken={auth.csrf_token} />
    {/each}
  {/if}
  {#if captureDateCandidateBackfillEnabled}
    {#each ownerMemberships as membership (membership.library_id)}
      <CaptureDateCandidateBackfill {membership} csrfToken={auth.csrf_token} />
    {/each}
  {/if}
  {#if taxonomyTagsEnabled}
    {#each auth.memberships.filter((membership) => taxonomyAdminLibraryIDs.includes(membership.library_id)) as membership (membership.library_id)}
      <TaxonomyCard
        libraryID={membership.library_id}
        libraryName={membership.library_name}
        csrfToken={auth.csrf_token}
      />
    {/each}
  {/if}
  {#if nextcloudEnabled}
    <article class="settings-card connector-card">
      <div class="connector-heading">
        <div><span class="eyebrow">External identity</span><h2>Nextcloud accounts</h2></div>
        <NextcloudFlowAction
          intent="link"
          csrfToken={auth.csrf_token}
          label="Connect Nextcloud"
          oncompleted={linked}
          disabled={disconnectingID !== ''}
        />
      </div>
      {#if connectorMessage}<p class="form-message" class:error={connectorMessage.includes('could not') || connectorMessage.includes('expired')} aria-live="polite">{connectorMessage}</p>{/if}
      {#if loadingConnectors}
        <p class="settings-note" aria-live="polite">Loading connected accounts…</p>
      {:else if connectors.length === 0}
        <p class="settings-note">Connect a Nextcloud account once, then use it as a separate Carlina sign-in method.</p>
      {:else}
        <ul class="connector-list">
          {#each connectors as connector (connector.id)}
            <li>
              <div class="connector-mark" aria-hidden="true">NC</div>
              <div>
                <strong>{connector.display_name || connector.login_name}</strong>
                <span>{connector.login_name} · {new URL(connector.server_url).host}</span>
                <small>Verified {formatDate(connector.verified_at)}</small>
              </div>
              <div class="connector-actions">
                {#if confirmingID === connector.id}
                  <span>Remove Carlina access and the Nextcloud app password?</span>
                  <button class="danger-action" type="button" onclick={() => disconnect(connector)} disabled={disconnectingID === connector.id}>
                    {disconnectingID === connector.id ? 'Disconnecting…' : 'Confirm disconnect'}
                  </button>
                  <button class="quiet-action" type="button" onclick={() => (confirmingID = '')} disabled={disconnectingID === connector.id}>Cancel</button>
                {:else}
                  <button class="quiet-action" type="button" onclick={() => disconnect(connector)}>Disconnect</button>
                {/if}
              </div>
            </li>
          {/each}
        </ul>
      {/if}
    </article>
  {/if}
  {#if sourceEnabled}
    <article id="source-settings" class="settings-card source-card" tabindex="-1">
      <div class="connector-heading">
        <h2>Sources</h2>
        <button class="secondary-action" type="button" onclick={loadSources} disabled={loadingSources}>Refresh</button>
      </div>
      <p class="settings-note">Add a folder to start importing its photos automatically. Originals stay in place; discovery and previews continue in the background.</p>
      {#if sourceMessage}<p class="form-message success" role="status">{sourceMessage}</p>{/if}
      {#if sourceError}<p class="form-message error" role="alert">{sourceError}</p>{/if}
      {#if nextcloudEnabled && connectors.length > 0 && contributingMemberships.length > 0}
        <form class="source-form" aria-label="Add Nextcloud source" onsubmit={addDAVSource}>
          <label><span>Nextcloud account</span><select bind:value={sourceConnectorID} required>
            {#each connectors as connector (connector.id)}<option value={connector.id}>{connector.display_name || connector.login_name}</option>{/each}
          </select></label>
          <label><span>Carlina library</span><select bind:value={sourceLibraryID} required>
            {#each contributingMemberships as membership (membership.library_id)}<option value={membership.library_id}>{membership.library_name} · {membership.role}</option>{/each}
          </select></label>
          <NextcloudDirectoryPicker
            connectorID={sourceConnectorID}
            connectorLabel={sourceConnectorLabel}
            csrfToken={auth.csrf_token}
            bind:path={sourceRootPath}
            disabled={savingSource}
          />
          <button class="primary-action" type="submit" disabled={savingSource}>{savingSource ? 'Adding…' : 'Add folder'}</button>
        </form>
      {:else if nextcloudEnabled && !loadingConnectors && auth.memberships.length > 0}
        <p class="settings-note">Connect Nextcloud and obtain a contributor, manager, or owner role before adding a source folder.</p>
      {/if}
      {#if auth.user.system_role === 'admin'}
        <div class="source-local-form">
          <h3>Configured local root</h3>
          {#if loadingLocalRoots}
            <p class="settings-note" role="status">Loading configured local roots…</p>
          {:else if localRoots.length === 0}
            <p class="settings-note" role="status">No local source roots are configured for this server.</p>
          {:else if sourceManagementMemberships.length === 0}
            <p class="settings-note">A system administrator also needs an owner or manager role in a library to add a local source.</p>
          {:else}
            <form class="source-form" aria-label="Add read-only local source" onsubmit={addLocalSource}>
              <label><span>Configured root</span><select bind:value={sourceLocalRootID} required>
                {#each localRoots as root (root.id)}<option value={root.id}>{root.label}</option>{/each}
              </select></label>
              <ConfiguredLocalDirectoryPicker
                rootID={sourceLocalRootID}
                rootLabel={sourceLocalRootLabel}
                csrfToken={auth.csrf_token}
                bind:path={sourceLocalRootPath}
                disabled={savingSource}
              />
              <label><span>Carlina library</span><select bind:value={sourceLocalLibraryID} required>
                {#each sourceManagementMemberships as membership (membership.library_id)}<option value={membership.library_id}>{membership.library_name} · {membership.role}</option>{/each}
              </select></label>
              <button class="primary-action" type="submit" disabled={savingSource}>{savingSource ? 'Authorizing…' : 'Authorize local source'}</button>
            </form>
          {/if}
        </div>
      {/if}
      {#if loadingSources && sources.length === 0}
        <p class="settings-note" role="status">Loading sources…</p>
      {:else if sources.length > 0}
        <ul class="source-list">
          {#each sources as source (source.id)}
            <li>
              <div class="source-mark" aria-hidden="true">{source.kind === 'local_readonly' ? 'LOCAL' : 'DAV'}</div>
              <div class="source-identity">
                <strong>{sourceRootLabel(source)}</strong>
                <span>{sourceDescription(source)}</span>
                <small>{sourceProviderLabel(source)}</small>
                {#if source.kind === 'local_readonly' && !source.runtime_available}
                  <small class="failed">Configured root unavailable · cached items are hidden</small>
                {/if}
                {#if source.state === 'inaccessible'}
                  <small class="failed">Source access needs checking · photographs are hidden until discovery completes successfully</small>
                {/if}
                {#if source.latest_scan}
                  <small class:failed={source.latest_scan.state === 'failed'}>
                    {source.latest_scan.state === 'completed'
                      ? `${source.latest_scan.objects_seen} records observed in ${source.latest_scan.directories_processed} folders`
                      : source.latest_scan.state === 'running'
                        ? `${source.latest_scan.pending_directories} folders waiting at the last checkpoint`
                        : `Discovery stopped: ${source.latest_scan.failure_code || source.latest_scan.state}`}
                  </small>
                {:else}<small>Not discovered yet</small>{/if}
                <small>{automaticRefreshStatus(source)}</small>
              </div>
              <div class="source-actions">
                <PhotoOptionsMenu id={`source-options-${source.id}`} label="Source options">
                {#if permissionsFor(source).canScan}
                  <button class="secondary-action" type="button" onclick={() => discover(source)} disabled={scanningSourceID !== '' || removingSourceID !== ''}>
                    {scanningSourceID === source.id ? 'Discovering…' : source.latest_scan?.state === 'running' ? 'Continue discovery' : source.state === 'inaccessible' ? 'Check access' : 'Discover now'}
                  </button>
                {/if}
                {#if permissionsFor(source).canBrowse}
                  <button class="quiet-action" type="button" onclick={() => toggleSourceObjects(source)} disabled={loadingObjectsID !== '' || removingSourceID !== ''} aria-expanded={expandedSourceID === source.id}>
                    {loadingObjectsID === source.id ? 'Loading files…' : expandedSourceID === source.id ? 'Hide files' : 'Show files'}
                  </button>
                {/if}
                {#if permissionsFor(source).canRevoke}
                  <button class="quiet-action" type="button" onclick={() => revokeSource(source)} disabled={scanningSourceID !== '' || removingSourceID !== ''}>{removingSourceID === source.id ? 'Removing…' : 'Remove'}</button>
                {/if}
                </PhotoOptionsMenu>
              </div>
              {#if expandedSourceID === source.id && permissionsFor(source).canBrowse}
                <div class="source-object-panel">
                  <div class="source-object-heading">
                    <div>
                      <strong>Discovered images</strong>
                      <span>{sourceObjects[source.id]?.length ?? 0} files shown · current active inventory</span>
                    </div>
                    <button class="quiet-action" type="button" onclick={() => refreshSourceObjects(source)} disabled={loadingObjectsID !== ''}>Refresh files</button>
                  </div>
                  {#if loadingObjectsID === source.id && !(source.id in sourceObjects)}
                    <p class="settings-note" aria-live="polite">Loading discovered files…</p>
                  {:else if (sourceObjects[source.id]?.length ?? 0) === 0}
                    <p class="settings-note">No active image files have been discovered under this root yet.</p>
                  {:else}
                    <ul class="source-object-list">
                      {#each sourceObjects[source.id] as object (object.id)}
                        <li>
                          <div class="source-object-icon" aria-hidden="true">{object.media_type?.split('/')[1]?.toUpperCase() || 'IMG'}</div>
                          <div class="source-object-identity">
                            <strong>{object.name}</strong>
                            <span title={object.path}>{object.path}</span>
                            <small>{formatBytes(object.content_length)} · {object.media_type || 'Unknown image type'}</small>
                          </div>
                          <div class="source-object-state" class:failed={object.materialization?.state === 'failed'}>
                            {object.materialization?.state === 'cached' && object.materialization.inspection_state === 'succeeded'
                              ? 'Catalog metadata ready'
                              : object.materialization?.state === 'cached' && object.materialization.inspection_state === 'dead'
                                ? 'Metadata inspection failed'
                                : object.materialization?.state === 'cached'
                                  ? 'Cached for inspection'
                                  : object.materialization?.state === 'requested'
                                    ? 'Preparation queued'
                                    : object.materialization?.state === 'failed'
                                      ? `Failed · ${object.materialization.failure_code || 'retry available'}`
                                      : canMaterialize(object)
                                        ? 'Not prepared'
                                        : 'Stable version unavailable'}
                          </div>
                          <div class="source-object-actions">
                            <a class="quiet-action" href={originalURL(source.id, object.id)}>Original</a>
                            {#if permissionsFor(source).canMaterialize}
                              <button class="secondary-action" type="button" onclick={() => prepareObject(source, object)} disabled={preparingObjectID !== '' || !canMaterialize(object) || object.materialization?.state === 'requested' || object.materialization?.state === 'cached'}>
                                {preparingObjectID === object.id
                                  ? 'Queuing…'
                                  : object.materialization?.state === 'failed'
                                    ? 'Retry preparation'
                                    : object.materialization?.state === 'requested'
                                      ? 'Queued'
                                      : object.materialization?.state === 'cached'
                                        ? 'Cached'
                                        : 'Prepare for gallery'}
                              </button>
                            {/if}
                          </div>
                        </li>
                      {/each}
                    </ul>
                  {/if}
                </div>
              {/if}
              {#if source.state !== 'revoked' && permissionsFor(source).canManageSelection}
                <SourceConfigurationEditor sourceID={source.id} csrfToken={auth.csrf_token} />
              {/if}
            </li>
          {/each}
        </ul>
      {:else}
        <p class="settings-note" role="status">No active sources are available to this account yet.</p>
      {/if}
    </article>
  {/if}
</section>

<style>
  .source-local-form {
    display: grid;
    gap: 10px;
    padding-top: 2px;
    border-top: 1px solid var(--line);
  }

  .source-local-form h3 {
    margin: 0;
    font-family: Georgia, 'Times New Roman', serif;
    font-size: 15px;
    font-weight: 500;
  }
</style>
