<script lang="ts">
  import { untrack } from 'svelte';
  import { APIError, type AuthenticatedSession, type Membership } from './auth';
  import {
    controlLibrarySearch, cpuMaintenanceStatus, isBrowserSearchSpace, isRecommendedCPUSpace, isVertexEmbeddingSpace,
    librarySearchError, loadLibrarySearch, loadCPUMaintenance, loadEmbeddingProcessingSources, preferredBrowserSearchSpace, searchIndexProgress, searchSpaceLabel, setCPUMaintenance, startLibrarySearch, vectorPayloadEstimate,
    type CPUMaintenance, type SearchIndexRun, type SearchProvider, type SearchSpace, type EmbeddingProcessingSource
  } from './library-semantic-search';

  let { auth, membership, enabled, policyState, onopenproviders }: {
    auth: AuthenticatedSession;
    membership: Membership;
    enabled: boolean;
    policyState: 'active' | 'inactive' | 'loading' | 'unavailable';
    onopenproviders?: () => void;
  } = $props();

  let providers = $state<SearchProvider[]>([]);
  let spaces = $state<SearchSpace[]>([]);
  let runs = $state<SearchIndexRun[]>([]);
  let maintenance = $state<CPUMaintenance>();
  let maintenanceAvailable = $state(false);
  let loading = $state(false);
  let mutating = $state(false);
  let fresh = $state(false);
  let errorMessage = $state('');
  let actionMessage = $state('');
  let autoActivate = $state(true);
  let selectedSpaceID = $state('');
  let cloudApproved = $state(false);
  let allowManaged = $state(true);
  let processingSources = $state<EmbeddingProcessingSource[]>([]);
  let selectedSources = $state<string[]>([]);
  let sourcesLoaded = $state(false);
  let sourcesAvailable = $state(false);
  let purgeRunID = $state('');
  let controller: AbortController | undefined;
  let pollTimer: ReturnType<typeof setTimeout> | undefined;
  let requestGeneration = 0;
  let scopeGeneration = 0;
  let unavailablePolls = 0;
  let disposed = false;

  const canManage = $derived(enabled && (auth.user.system_role === 'admin' || membership.role === 'owner' || membership.role === 'manager'));
  const availableSpaces = $derived(spaces.filter(isBrowserSearchSpace).sort((a, b) => Number(isRecommendedCPUSpace(b)) - Number(isRecommendedCPUSpace(a))));
  const selectedSpace = $derived(availableSpaces.find((space) => space.id === selectedSpaceID));
  const selectedReady = $derived(Boolean(selectedSpace && selectedSpace.state === 'active' && providers.some((provider) => provider.id === selectedSpace.provider_id && provider.state === 'active')));
  const cloudSelected = $derived(Boolean(selectedSpace && isVertexEmbeddingSpace(selectedSpace)));
  const optionalSelected = $derived(Boolean(selectedSpace && !isRecommendedCPUSpace(selectedSpace)));
  const requiresDisclosure = $derived(Boolean(selectedSpace && providers.find((provider) => provider.id === selectedSpace.provider_id)?.requires_disclosure !== false));
  const disclosableSources = $derived(processingSources.filter((source) => source.kind !== 'local_readonly' || membership.role === 'owner'));
  const activeRun = $derived(runs.find((run) => run.active));
  const updatingSelectedIndex = $derived(Boolean(activeRun && selectedSpace && activeRun.space.id === selectedSpace.id));
  const indexActionLabel = $derived(`${updatingSelectedIndex ? 'Update' : 'Build'} ${cloudSelected ? 'Google Cloud search index' : selectedSpace && isRecommendedCPUSpace(selectedSpace) ? 'CPU search index' : 'selected model’s index'}`);
  const buildingRun = $derived(runs.find((run) => run.state === 'building'));
  const canEnableMaintenance = $derived(Boolean(activeRun && isRecommendedCPUSpace(activeRun.space) &&
    ['ready', 'ready_partial'].includes(activeRun.state) && policyState === 'active' &&
    activeRun.space.state === 'active' && providers.some((provider) => provider.id === activeRun.space.provider_id && provider.state === 'active' && !provider.requires_disclosure)));
  const busy = $derived(loading || mutating);

  function retireRequests() {
    requestGeneration += 1;
    controller?.abort();
    if (pollTimer) clearTimeout(pollTimer);
    pollTimer = undefined;
  }

  $effect(() => {
    const scope = `${auth.user.id}:${auth.session.id}:${auth.csrf_token}:${membership.library_id}:${membership.role}:${membership.revision}:${enabled}`;
    const permitted = canManage;
    void scope;
    untrack(() => {
      disposed = false;
      scopeGeneration += 1;
      retireRequests();
      runs = [];
      maintenance = undefined;
      maintenanceAvailable = false;
      spaces = [];
      providers = [];
      selectedSpaceID = '';
      cloudApproved = false;
      allowManaged = true; processingSources = []; selectedSources = []; sourcesLoaded = false; sourcesAvailable = false;
      purgeRunID = '';
      fresh = false;
      loading = false;
      mutating = false;
      errorMessage = '';
      actionMessage = '';
      unavailablePolls = 0;
      if (permitted) void refresh();
    });
    return () => { disposed = true; scopeGeneration += 1; retireRequests(); };
  });

  function current(generation: number) { return !disposed && generation === requestGeneration; }

  function schedulePoll() {
    if (disposed || !fresh || !canManage || document.visibilityState === 'hidden') return;
    if (!maintenance?.enabled && !buildingRun && !runs.some((run) => run.state === 'purging') && (!selectedSpace || selectedReady || unavailablePolls++ >= 12)) return;
    const interval = maintenance?.state === 'watching' && !buildingRun ? 30_000 : 5000;
    pollTimer = setTimeout(() => { pollTimer = undefined; void refresh(); }, interval);
  }

  async function refresh() {
    if (!canManage || disposed || busy) return;
    retireRequests();
    const generation = requestGeneration;
    const requestController = new AbortController();
    controller = requestController;
    const deadline = setTimeout(() => requestController.abort(), 15_000);
    loading = true;
    errorMessage = '';
    try {
      const [result, sourceResult, maintenanceResult] = await Promise.all([
        loadLibrarySearch(membership.library_id, requestController.signal),
        loadEmbeddingProcessingSources(membership.library_id, requestController.signal).then((sources) => ({ available: true, sources }), () => ({ available: false, sources: [] as EmbeddingProcessingSource[] })),
        loadCPUMaintenance(membership.library_id, requestController.signal).then((status) => ({ available: true, status }), () => ({ available: false, status: undefined }))
      ]);
      if (!current(generation)) return;
      providers = result.providers;
      spaces = result.spaces;
      runs = result.runs;
      maintenance = maintenanceResult.status;
      maintenanceAvailable = maintenanceResult.available;
      processingSources = sourceResult.sources;
      sourcesAvailable = sourceResult.available;
      if (!sourcesLoaded && sourceResult.available) {
        selectedSources = sourceResult.sources.filter((source) => source.kind !== 'local_readonly' || membership.role === 'owner').slice(0, 256).map((source) => source.id);
        sourcesLoaded = true;
      } else {
        const liveIDs = new Set(sourceResult.sources.filter((source) => source.kind !== 'local_readonly' || membership.role === 'owner').map((source) => source.id));
        const retained = selectedSources.filter((id) => liveIDs.has(id));
        if (retained.length !== selectedSources.length) cloudApproved = false;
        selectedSources = retained;
      }
      if (!result.spaces.some((space) => space.id === selectedSpaceID && isBrowserSearchSpace(space))) {
        selectedSpaceID = preferredBrowserSearchSpace(result.spaces)?.id ?? '';
        cloudApproved = false;
      }
      fresh = true;
    } catch (error) {
      if (!current(generation)) return;
      fresh = false;
      if (error instanceof APIError && [401, 403, 404].includes(error.status)) {
        runs = []; spaces = []; providers = []; maintenance = undefined; maintenanceAvailable = false;
      }
      errorMessage = librarySearchError(error);
    } finally {
      clearTimeout(deadline);
      if (current(generation)) { loading = false; schedulePoll(); }
    }
  }

  async function changeMaintenance(enable: boolean) {
    if (!canManage || !fresh || busy || disposed || !maintenanceAvailable || !maintenance || (enable && (!canEnableMaintenance || !activeRun || buildingRun))) return;
    retireRequests();
    const generation = requestGeneration;
    const scope = scopeGeneration;
    const requestController = new AbortController();
    controller = requestController;
    const deadline = setTimeout(() => requestController.abort(), 20_000);
    mutating = true;
    errorMessage = '';
    actionMessage = '';
    try {
      const status = await setCPUMaintenance(membership.library_id, maintenance.generation, enable,
        enable ? activeRun?.id : undefined, auth.csrf_token, requestController.signal);
      if (current(generation)) {
        maintenance = status;
        actionMessage = enable ? 'Automatic CPU updates enabled. The first catch-up batch is scheduled.'
          : 'Automatic CPU updates paused. Your current index remains available.';
      }
    } catch (error) {
      if (current(generation)) errorMessage = librarySearchError(error);
    } finally {
      clearTimeout(deadline);
      if (current(generation)) {
        mutating = false;
        fresh = false;
        const mutationError = errorMessage;
        await refresh();
        if (mutationError && !disposed && scope === scopeGeneration && !errorMessage) errorMessage = mutationError;
      }
    }
  }

  async function act(action: 'build' | 'cancel' | 'activate' | 'purge', run?: SearchIndexRun) {
    if (!canManage || !fresh || busy || disposed) return;
    if (action === 'build' && (!selectedSpace || !selectedReady || policyState !== 'active' || buildingRun || ((optionalSelected || requiresDisclosure) && !cloudApproved) || (requiresDisclosure && !allowManaged && !selectedSources.length))) return;
    if (action !== 'build' && (!run || (action !== 'purge' && !isBrowserSearchSpace(run.space)))) return;
    if (action === 'activate' && run && !isRecommendedCPUSpace(run.space) && (!cloudApproved || selectedSpaceID !== run.space.id)) return;
    if (action === 'purge' && (!run || run.active || purgeRunID !== run.id || !['ready', 'ready_partial', 'failed', 'cancelled'].includes(run.state))) return;
    retireRequests();
    const generation = requestGeneration;
    const scope = scopeGeneration;
    const requestController = new AbortController();
    controller = requestController;
    const deadline = setTimeout(() => requestController.abort(), 20_000);
    mutating = true;
    errorMessage = '';
    actionMessage = '';
    try {
      if (action === 'build' && selectedSpace) {
        const isUpdate = updatingSelectedIndex;
        await startLibrarySearch(membership.library_id, selectedSpace.id, autoActivate, auth.csrf_token, requestController.signal, fetch, {
          allowManaged, sourceBindingIDs: requiresDisclosure ? [...selectedSources] : undefined,
          approveExternalProcessing: requiresDisclosure && cloudApproved
        });
        if (current(generation)) actionMessage = isUpdate
          ? 'Index update started. Matching embeddings will be reused; your current index stays available.'
          : 'Index build started. You can keep browsing while it runs.';
      } else if (run) {
        await controlLibrarySearch(membership.library_id, run.id, action as 'cancel' | 'activate' | 'purge', auth.csrf_token, requestController.signal);
        if (current(generation)) { purgeRunID = ''; actionMessage = action === 'cancel' ? 'The index build was cancelled.' : action === 'purge' ? 'The retained index is being removed. Photos and previews are kept.' : 'The selected index is now in use.'; }
      }
    } catch (error) {
      if (current(generation)) errorMessage = librarySearchError(error);
    } finally {
      clearTimeout(deadline);
      if (current(generation)) {
        mutating = false;
        fresh = false;
        // A response can be lost after commit. Read authority again before a
        // second build or control action is permitted.
        const mutationError = errorMessage;
        await refresh();
        if (mutationError && !disposed && scope === scopeGeneration && !errorMessage) errorMessage = mutationError;
      }
    }
  }

  function stateLabel(run: SearchIndexRun) {
    return ({ building: 'Building', ready: 'Ready', ready_partial: 'Ready with failures', failed: 'Failed', cancelled: 'Cancelled', purging: 'Removing', purged: 'Removed' })[run.state];
  }
</script>

<svelte:document onvisibilitychange={() => { if (document.visibilityState === 'visible') void refresh(); }} />

{#if canManage}
  <article class="settings-card library-semantic-search" aria-labelledby={`library-search-${membership.library_id}`}>
    <header>
      <div><span class="eyebrow">Photo search</span><h2 id={`library-search-${membership.library_id}`}>Search by meaning</h2></div>
      <span class="library-name">{membership.library_name}</span>
    </header>
    <p>Build an index to find photos using everyday descriptions. Local CPU search is recommended. Qwen, EmbeddingGemma 2 and Google Cloud are optional. Each library has its own index; a replacement can be prepared while the current one stays in use.</p>
    {#if activeRun}
      <section class="index-readout" aria-label="Current search index">
        <strong>Current index snapshot · {activeRun.space.display_name}</strong>
        <span>{searchIndexProgress(activeRun)}</span>
      </section>
    {:else if fresh}
      <p class="index-note">No search index is active for this library yet. Ordinary browsing is available.</p>
    {/if}
    {#if buildingRun}
      <section class="index-readout" aria-label="Index build progress">
        <strong>Building · {buildingRun.space.display_name}</strong>
        <span role="status" aria-live="polite">{searchIndexProgress(buildingRun)}</span>
        {#if buildingRun.enumeration_complete && buildingRun.total_items > 0}<progress max={buildingRun.total_items} value={buildingRun.succeeded_items + buildingRun.failed_items + buildingRun.skipped_items} aria-label="Photos accounted for in index build"></progress>{/if}
        {#if isBrowserSearchSpace(buildingRun.space)}<button class="quiet-action" type="button" onclick={() => void act('cancel', buildingRun)} disabled={busy || !fresh}>Cancel this build</button>{/if}
      </section>
    {/if}
    {#if fresh && !availableSpaces.length}
      <p class="index-note">No supported search profile is configured. An administrator can connect local CPU search or Google Cloud in provider settings.</p>
      {#if auth.user.system_role === 'admin' && onopenproviders}<button class="secondary-action" type="button" onclick={onopenproviders}>Set up photo search</button>{/if}
    {:else if selectedSpace}
      <label class="index-provider">Search provider
        <select bind:value={selectedSpaceID} disabled={busy} onchange={() => { cloudApproved = false; unavailablePolls = 0; }}>
          {#each availableSpaces as space (space.id)}<option value={space.id}>{searchSpaceLabel(space)}</option>{/each}
        </select>
      </label>
      {#if !selectedReady}<p class="index-note">The selected provider is not ready. Check its connection in provider settings, then refresh status.</p>{/if}
      {#if policyState === 'inactive'}<p class="index-note">Activate this library’s image-preparation policy before building an index.</p>
      {:else if policyState === 'loading'}<p class="index-note">Checking the library’s image-preparation policy…</p>
      {:else if policyState === 'unavailable'}<p class="index-note">The image-preparation policy could not be checked. Reload the library settings before building.</p>{/if}
      <fieldset class="processing-scope" disabled={busy}>
        <legend>Photos to index</legend>
        <label class="index-auto-use"><input type="checkbox" bind:checked={allowManaged} onchange={() => { cloudApproved = false; }} /><span>Include photos uploaded directly to Carlina</span></label>
        {#if requiresDisclosure}
          <p class="index-note">Select the source folders this service may process. Their semantic-search folder rules also apply.</p>
          {#each disclosableSources as source (source.id)}<label class="index-auto-use"><input type="checkbox" checked={selectedSources.includes(source.id)} onchange={(event) => { selectedSources = event.currentTarget.checked ? [...selectedSources, source.id] : selectedSources.filter((id) => id !== source.id); cloudApproved = false; }} disabled={!selectedSources.includes(source.id) && selectedSources.length >= 256} /><span>{source.name}</span></label>{/each}
          {#if !sourcesAvailable}<p class="index-note">Source folders could not be loaded. This build can include only explicitly selected direct uploads; refresh status to load folders.</p>
          {:else if !disclosableSources.length}<p class="index-note">No source folders are available for your approval. A Nextcloud connector’s owner, or the library owner for local folders, must approve those inputs.</p>{/if}
        {:else}<p class="index-note">Source photos follow library inclusion and each source’s semantic-search folder rules.</p>{/if}
      </fieldset>
      {#if cloudSelected}
        <label class="index-auto-use"><input type="checkbox" bind:checked={cloudApproved} disabled={busy} /><span>Send this library’s eligible photo previews and search queries to Google Cloud. Google charges may apply. Originals and photo locations are excluded.</span></label>
      {:else if optionalSelected || requiresDisclosure}
        <label class="index-auto-use"><input type="checkbox" bind:checked={cloudApproved} disabled={busy} /><span>Use {selectedSpace.display_name} for this library’s eligible photo previews and search queries. I have checked the service’s processing destination.</span></label>
      {/if}
      <p class="index-note">Update the index after importing or changing photos, or enable automatic CPU updates below. Matching embeddings are reused; new or changed previews are processed. Each update covers its starting photo snapshot.</p>
      {#if maintenance?.enabled}<p class="index-note">Starting a manual build or choosing a retained index pauses automatic updates.</p>{/if}
      <p class="index-note">Changing the model, dimensions or preprocessing creates a separate index. A model you haven’t used needs new embeddings for every eligible photo; matching saved embeddings can be reused when switching back. Existing previews and originals are kept.</p>
      {#if activeRun}<p class="index-note">Your current index stays usable while the replacement builds. It will be retained for switching back; its matching model must still be available. Remove retained indexes below when you no longer need them.</p>{/if}
      <label class="index-auto-use"><input type="checkbox" bind:checked={autoActivate} disabled={busy} /><span>Use the new index automatically when ready</span></label>
      <button class="primary-action" type="button" onclick={() => void act('build')} disabled={busy || !fresh || !selectedReady || policyState !== 'active' || Boolean(buildingRun) || ((optionalSelected || requiresDisclosure) && !cloudApproved) || (requiresDisclosure && !allowManaged && !selectedSources.length)}>{mutating ? 'Updating…' : indexActionLabel}</button>
      <details class="index-details"><summary>Model and input details</summary>
        {#if cloudSelected}<p>Gemini Embedding 2 · 768 dimensions · Google’s global endpoint. Uses stripped, full-frame catalogue JPEGs up to 768 pixels and raw text queries.</p>
        {:else if isRecommendedCPUSpace(selectedSpace)}<p>SigLIP2 ViT-B/16 · 768 dimensions. Uses stripped, full-frame catalogue JPEGs up to 768 pixels; the model preprocesses them at 224 × 224.</p>
        {:else}<p>{selectedSpace.display_name} · {selectedSpace.dimension.toLocaleString()} dimensions. Uses stripped, full-frame catalogue JPEGs up to 768 pixels. Model preprocessing is pinned in the administrator’s validated profile.</p>{/if}
      </details>
    {/if}
    <section class="index-maintenance" aria-labelledby={`cpu-maintenance-${membership.library_id}`}>
      <div><span class="eyebrow">Keep search current</span><h3 id={`cpu-maintenance-${membership.library_id}`}>Automatic CPU updates</h3></div>
      <p>Keep this library’s local CPU index up to date as photos arrive. Your current index stays usable while an update builds.</p>
      {#if loading && !maintenance}<p class="index-note">Checking automatic-update status…</p>
      {:else if maintenanceAvailable && maintenance}
        <p class="maintenance-status" role="status">{cpuMaintenanceStatus(maintenance)}</p>
        {#if maintenance.enabled && maintenance.state === 'batching' && maintenance.next_update_at}
          <p class="index-note">Next batch no earlier than {new Date(maintenance.next_update_at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' })}. An existing build finishes first.</p>
        {/if}
        {#if maintenance.enabled}
          <button class="secondary-action" type="button" onclick={() => void changeMaintenance(false)} disabled={busy || !fresh}>Pause automatic updates</button>
        {:else}
          {#if !canEnableMaintenance}<p class="index-note">Build and use a local CPU index first. Its service and image-preparation policy must be available before automatic updates can be enabled.</p>{/if}
          <button class="secondary-action" type="button" onclick={() => void changeMaintenance(true)} disabled={busy || !fresh || !canEnableMaintenance || Boolean(buildingRun)}>Enable automatic updates</button>
        {/if}
      {:else}<p class="index-note">Automatic-update status could not be read. Refresh search status before changing it.</p>{/if}
      <details class="index-details"><summary>How automatic updates work</summary>
        <p>Changes are batched after 30 seconds of quiet, with at most one automatic build starting every five minutes. Longer builds finish first. This runs on the server; you can close this page.</p>
        <p>Updates use the current CPU index’s source choices and direct-upload setting, following each source’s current folder rules. Newly connected sources need a new explicit index choice. Qwen, EmbeddingGemma and Google Cloud remain manual.</p>
        <p>Pause stops unfinished automatic work and keeps the current index. Manual builds and index selection also pause automatic updates. Updates retain the current and previous automatic index; cleanup of an older index finishes on a later check while enabled. Manual indexes, originals and previews are kept.</p>
      </details>
    </section>
    {#if runs.length}
      <details class="index-details"><summary>Recent index builds</summary>
        <p>Up to 100 recent builds are read, including the current index. The ten newest are shown here.</p>
        <ol>{#each runs.slice(0, 10) as run (run.id)}<li>
          <div><strong>{run.space.display_name} · {stateLabel(run)}{run.active ? ' · In use' : ''}</strong><span>{searchIndexProgress(run)}</span>{#if run.state !== 'purged'}<span>Vector payload ≈ {vectorPayloadEstimate(run.succeeded_items, run.space.dimension)}; database overhead is additional.</span>{/if}</div>
          <div class="index-actions">
            {#if !run.active && (run.state === 'ready' || run.state === 'ready_partial') && isBrowserSearchSpace(run.space)}<button class="secondary-action" type="button" onclick={() => void act('activate', run)} disabled={busy || !fresh || (!isRecommendedCPUSpace(run.space) && (!cloudApproved || selectedSpaceID !== run.space.id))}>Use this index</button>{/if}
            {#if !run.active && ['ready', 'ready_partial', 'failed', 'cancelled'].includes(run.state)}
              {#if purgeRunID === run.id}
                <p>Remove this index permanently? Switching back will require rebuilding it. Photos and previews are kept.</p>
                <button class="secondary-action" type="button" onclick={() => void act('purge', run)} disabled={busy || !fresh}>Confirm index removal</button>
                <button class="quiet-action" type="button" onclick={() => { purgeRunID = ''; }} disabled={busy}>Keep this index</button>
              {:else}<button class="quiet-action" type="button" onclick={() => { purgeRunID = run.id; }} disabled={busy || !fresh}>Remove retained index</button>{/if}
            {/if}
          </div>
        </li>{/each}</ol>
      </details>
    {/if}
    {#if errorMessage}<p class="form-message error" role="alert">{errorMessage}</p>{/if}
    {#if actionMessage}<p class="form-message success" role="status">{actionMessage}</p>{/if}
    <button class="quiet-action index-refresh" type="button" onclick={() => { unavailablePolls = 0; void refresh(); }} disabled={busy}>{loading ? 'Refreshing…' : 'Refresh search status'}</button>
  </article>
{/if}

<style>
  .index-maintenance { display: grid; gap: 18px; padding-top: 26px; border-top: 1px solid var(--line); }
  .index-maintenance h3 { margin: 6px 0 0; font-family: Georgia, 'Times New Roman', serif; font-size: 24px; font-weight: 400; line-height: 1.35; }
  .index-maintenance .secondary-action { justify-self: start; }
  .maintenance-status { color: var(--ink); font-weight: 600; }
  .processing-scope { display: grid; gap: 18px; min-width: 0; margin: 0; padding: 22px 0; border: 0; border-block: 1px solid var(--line); }
  .processing-scope legend { padding: 0 0 12px; color: var(--ink); font-size: 14px; font-weight: 600; }
  .library-semantic-search { display: grid; gap: 22px; padding: clamp(24px, 3vw, 36px); box-shadow: none; background: var(--paper-raised); }
  header { display: flex; align-items: start; justify-content: space-between; gap: 20px; }
  h2 { margin: 6px 0 0; font-family: Georgia, 'Times New Roman', serif; font-size: 29px; font-weight: 400; line-height: 1.3; }
  .library-name { color: var(--ink-soft); font-size: 13px; line-height: 1.7; }
  p { margin: 0; max-width: 76ch; color: var(--ink-soft); font-size: 14px; line-height: 1.8; }
  .index-readout { display: grid; gap: 12px; padding: 20px 0; border-top: 1px solid var(--line); border-bottom: 1px solid var(--line); }
  .index-readout strong, li strong { color: var(--ink); font-size: 14px; font-weight: 600; line-height: 1.6; }
  .index-readout span, li span { color: var(--ink-soft); font-size: 13px; line-height: 1.7; }
  .index-readout button { justify-self: start; min-height: 44px; }
  .index-readout progress { width: 100%; max-width: 560px; height: 8px; accent-color: var(--purple); }
  .index-auto-use { display: flex; align-items: center; gap: 12px; min-height: 44px; color: var(--ink-soft); font-size: 14px; line-height: 1.7; cursor: pointer; }
  .index-auto-use input { width: 18px; height: 18px; accent-color: var(--purple); }
  .index-provider { display: grid; gap: 10px; max-width: 540px; color: var(--ink); font-size: 14px; line-height: 1.7; }
  .index-provider select { min-height: 44px; max-width: 100%; padding: 10px 12px; border: 1px solid var(--line); border-radius: 6px; background: var(--paper); color: var(--ink); font: inherit; }
  .library-semantic-search > button { justify-self: start; min-height: 44px; }
  .library-semantic-search > button.primary-action { padding: 12px 24px; }
  .index-details { padding-top: 16px; border-top: 1px solid var(--line); }
  summary { box-sizing: border-box; min-height: 44px; padding: 8px 0; color: var(--ink); font-size: 14px; font-weight: 600; line-height: 1.7; cursor: pointer; }
  .index-details p { margin-top: 16px; font-size: 13px; }
  ol { display: grid; gap: 0; margin: 18px 0 0; padding: 0; list-style: none; }
  li { display: flex; align-items: center; justify-content: space-between; gap: 20px; padding: 20px 0; border-bottom: 1px solid var(--line); }
  li > div { display: grid; gap: 6px; min-width: 0; overflow-wrap: anywhere; }
  li .index-actions { justify-items: start; max-width: 40ch; gap: 12px; }
  li button { flex: none; min-height: 44px; }
  .library-semantic-search .form-message { font-size: 14px; line-height: 1.75; }
  summary:focus-visible, input:focus-visible { outline: 2px solid var(--purple); outline-offset: 3px; }
  @media (max-width: 600px) {
    header, li { align-items: start; flex-direction: column; }
    .library-semantic-search > button.primary-action { justify-self: stretch; }
  }
</style>
