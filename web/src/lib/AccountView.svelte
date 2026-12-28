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
    cancelSourcePreparation,
    createSource,
    getLatestSourcePreparation,
    getSourcePreparation,
    getSourcePreparationStages,
    listConfiguredLocalRoots,
    listSourceObjects,
    listSources,
    removeSource,
    requestSourceMaterialization,
    retrySourcePreparation,
    scanSource,
    startSourcePreparation,
    sourcePermissions,
    type LocalSourceRoot,
    type SourceBinding,
    type SourceObject,
    type SourcePreparation,
    type SourcePreparationStages
  } from './sources';
  import PhotoOptionsMenu from './PhotoOptionsMenu.svelte';
  import NextcloudFlowAction from './NextcloudFlowAction.svelte';
  import NextcloudDirectoryPicker from './NextcloudDirectoryPicker.svelte';
  import ConfiguredLocalDirectoryPicker from './ConfiguredLocalDirectoryPicker.svelte';
  import CaptureTimezoneSettings from './CaptureTimezoneSettings.svelte';
  import CaptureDateCandidateBackfill from './CaptureDateCandidateBackfill.svelte';
  import SourceConfigurationEditor from './SourceConfigurationEditor.svelte';
  import TaxonomyCard from './TaxonomyCard.svelte';
  import PreparationActivitySummary from './PreparationActivitySummary.svelte';
  import LibrarySemanticSearch from './LibrarySemanticSearch.svelte';
  import type {
    SourcePreparationActivityState,
    SourcePreparationStageState
  } from './preparation-activity';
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
  let sourcePreparations = $state<Record<string, SourcePreparation>>({});
  let startingPreparationSourceIDs = $state<Record<string, boolean>>({});
  let preparationActionBySourceID = $state<Record<string, 'cancel' | 'retry'>>({});
  let preparationErrorBySourceID = $state<Record<string, string>>({});
  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Non-reactive request/timer/DOM bookkeeping; visible state is published separately.
  const preparationPollTimers = new Map<string, ReturnType<typeof setTimeout>>();
  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Non-reactive request/timer/DOM bookkeeping; visible state is published separately.
  const preparationRequestGenerations = new Map<string, number>();
  let preparationPollingDisposed = false;
  let sourceRefreshTimer: ReturnType<typeof setTimeout> | undefined;
  let sourceRefreshAttempts = 0;
  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Non-reactive request/timer/DOM bookkeeping; visible state is published separately.
  const sourcePreparationStagePollTimers = new Map<string, ReturnType<typeof setTimeout>>();
  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Non-reactive request/timer/DOM bookkeeping; visible state is published separately.
  const sourcePreparationStageControllers = new Map<string, AbortController>();
  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Non-reactive request/timer/DOM bookkeeping; visible state is published separately.
  const sourcePreparationStageRequestGenerations = new Map<string, number>();
  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Non-reactive request/timer/DOM bookkeeping; visible state is published separately.
  const sourcePreparationStageKeys = new Map<string, string>();
  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Non-reactive request/timer/DOM bookkeeping; visible state is published separately.
  const sourcePreparationStagePollAttempts = new Map<string, number>();
  let sourcePreparationStagePollingDisposed = true;
  let sourcePreparationStageMounted = $state(false);
  let sourcePreparationStageReloading = $state(false);
  let sourcePreparationStageMutationPending = $state<Record<string, boolean>>({});
  let sourcePreparationActivityStates = $state<Record<string, SourcePreparationActivityState>>({});
  let sourcePreparationStageStates = $state<Record<string, SourcePreparationStageState>>({});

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

  const preparableSources = $derived(sources.filter((source) => permissionsFor(source).canMaterialize));

  function replaceSourcePreparationActivityState(
    sourceID: string,
    nextState: SourcePreparationActivityState | null
  ) {
    const next = { ...sourcePreparationActivityStates };
    if (nextState) next[sourceID] = nextState;
    else delete next[sourceID];
    sourcePreparationActivityStates = next;
  }

  function replaceSourcePreparationStageState(
    sourceID: string,
    nextState: SourcePreparationStageState | null
  ) {
    const next = { ...sourcePreparationStageStates };
    if (nextState) next[sourceID] = nextState;
    else delete next[sourceID];
    sourcePreparationStageStates = next;
  }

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

  const preparationIsActive = (preparation?: SourcePreparation) =>
    preparation?.state === 'queued' || preparation?.state === 'running';

  const preparationStateLabel = (preparation: SourcePreparation) => {
    switch (preparation.state) {
      case 'queued':
        return 'Preparation queued';
      case 'running':
        return 'Preparing selected photos';
      case 'enqueued':
        return 'Photos queued';
      case 'cancelled':
        return 'Preparation cancelled';
      case 'failed':
        return 'Preparation failed';
    }
  };

  function replacePreparation(sourceID: string, preparation: SourcePreparation) {
    sourcePreparations = { ...sourcePreparations, [sourceID]: preparation };
    replaceSourcePreparationActivityState(sourceID, { state: 'ready', preparation });
  }

  function replacePreparationError(sourceID: string, message?: string) {
    const next = { ...preparationErrorBySourceID };
    if (message) next[sourceID] = message;
    else delete next[sourceID];
    preparationErrorBySourceID = next;
  }

  function setPreparationStarting(sourceID: string, starting: boolean) {
    const next = { ...startingPreparationSourceIDs };
    if (starting) next[sourceID] = true;
    else delete next[sourceID];
    startingPreparationSourceIDs = next;
  }

  function setPreparationAction(sourceID: string, action?: 'cancel' | 'retry') {
    const next = { ...preparationActionBySourceID };
    if (action) next[sourceID] = action;
    else delete next[sourceID];
    preparationActionBySourceID = next;
  }

  function stopPreparationPolling(sourceID: string) {
    const timer = preparationPollTimers.get(sourceID);
    if (timer !== undefined) clearTimeout(timer);
    preparationPollTimers.delete(sourceID);
  }

  function stopAllPreparationPolling() {
    for (const sourceID of [...preparationPollTimers.keys()]) stopPreparationPolling(sourceID);
  }

  function invalidatePreparationRequests(sourceID: string) {
    const generation = (preparationRequestGenerations.get(sourceID) ?? 0) + 1;
    preparationRequestGenerations.set(sourceID, generation);
    return generation;
  }

  function preparationRequestIsCurrent(sourceID: string, generation: number) {
    return !preparationPollingDisposed && preparationRequestGenerations.get(sourceID) === generation;
  }

  function setSourcePreparationStageMutationPending(sourceID: string, pending: boolean) {
    const next = { ...sourcePreparationStageMutationPending };
    if (pending) next[sourceID] = true;
    else delete next[sourceID];
    sourcePreparationStageMutationPending = next;
  }

  function stopSourcePreparationStageTimer(sourceID: string) {
    const timer = sourcePreparationStagePollTimers.get(sourceID);
    if (timer !== undefined) clearTimeout(timer);
    sourcePreparationStagePollTimers.delete(sourceID);
  }

  function invalidateSourcePreparationStage(
    sourceID: string,
    nextState: SourcePreparationStageState | null = null
  ) {
    stopSourcePreparationStageTimer(sourceID);
    sourcePreparationStageControllers.get(sourceID)?.abort();
    sourcePreparationStageControllers.delete(sourceID);
    sourcePreparationStageKeys.delete(sourceID);
    sourcePreparationStagePollAttempts.delete(sourceID);
    const generation = (sourcePreparationStageRequestGenerations.get(sourceID) ?? 0) + 1;
    sourcePreparationStageRequestGenerations.set(sourceID, generation);
    replaceSourcePreparationStageState(sourceID, nextState);
    return generation;
  }

  function stopAllSourcePreparationStagePolling() {
    const sourceIDs = new Set([
      ...sourcePreparationStageKeys.keys(),
      ...sourcePreparationStagePollTimers.keys(),
      ...sourcePreparationStageControllers.keys(),
      ...Object.keys(sourcePreparationStageStates),
      ...Object.keys(sourcePreparationStageMutationPending)
    ]);
    for (const sourceID of sourceIDs) invalidateSourcePreparationStage(sourceID);
    sourcePreparationStageMutationPending = {};
  }

  function sourcePreparationStageScopeIsCurrent(
    sourceID: string,
    scanID: string,
    preparationID: string,
    sourceRevision?: number,
    sourceAuthorityRevision?: number
  ) {
    const source = sources.find((item) => item.id === sourceID);
    const preparation = sourcePreparations[sourceID];
    return source?.latest_scan?.id === scanID &&
      source.latest_scan.state === 'completed' &&
      (sourceRevision === undefined || source.revision === sourceRevision) &&
      (sourceAuthorityRevision === undefined || source.authority_revision === sourceAuthorityRevision) &&
      preparation?.id === preparationID &&
      preparation.scan_id === scanID &&
      preparableSources.some((item) => item.id === sourceID);
  }

  function sourcePreparationStageRequestIsCurrent(
    sourceID: string,
    scanID: string,
    preparationID: string,
    sourceRevision: number,
    sourceAuthorityRevision: number,
    key: string,
    generation: number,
    controller: AbortController
  ) {
    return !sourcePreparationStagePollingDisposed &&
      !sourcePreparationStageReloading &&
      sourcePreparationStageKeys.get(sourceID) === key &&
      sourcePreparationStageRequestGenerations.get(sourceID) === generation &&
      sourcePreparationStageControllers.get(sourceID) === controller &&
      !controller.signal.aborted &&
      auth.session.id === key.split('\u0000', 1)[0] &&
      sourcePreparationStageScopeIsCurrent(sourceID, scanID, preparationID, sourceRevision, sourceAuthorityRevision);
  }

  function sourcePreparationStageDelay(sourceID: string) {
    const attempts = sourcePreparationStagePollAttempts.get(sourceID) ?? 0;
    return Math.min(1500 * 2 ** Math.min(attempts, 4), 15000);
  }

  function sourcePreparationStageKey(
    sessionID: string,
    source: SourceBinding,
    scanID: string,
    preparationID: string
  ) {
    return `${sessionID}\u0000${source.id}\u0000${source.revision}\u0000${source.authority_revision}\u0000${scanID}\u0000${preparationID}`;
  }

  function retainUnavailableSourcePreparationStage(sourceID: string) {
    const source = sources.find((item) => item.id === sourceID);
    const preparation = sourcePreparations[sourceID];
    if (source?.latest_scan?.state !== 'completed' || !preparation || preparation.scan_id !== source.latest_scan.id) return;
    sourcePreparationStageKeys.set(
      sourceID,
      sourcePreparationStageKey(auth.session.id, source, source.latest_scan.id, preparation.id)
    );
  }

  function scheduleSourcePreparationStagePoll(
    source: SourceBinding,
    scanID: string,
    preparationID: string,
    key: string,
    generation: number
  ) {
    if (sourcePreparationStagePollTimers.has(source.id) ||
        sourcePreparationStageStates[source.id]?.state !== 'refreshing' ||
        !sourcePreparationStageScopeIsCurrent(source.id, scanID, preparationID, source.revision, source.authority_revision) ||
        sourcePreparationStageKeys.get(source.id) !== key ||
        sourcePreparationStageRequestGenerations.get(source.id) !== generation) {
      return;
    }
    const delay = sourcePreparationStageDelay(source.id);
    sourcePreparationStagePollAttempts.set(
      source.id,
      (sourcePreparationStagePollAttempts.get(source.id) ?? 0) + 1
    );
    sourcePreparationStagePollTimers.set(
      source.id,
      setTimeout(() => {
        sourcePreparationStagePollTimers.delete(source.id);
        void refreshSourcePreparationStages(source, scanID, preparationID, key, generation);
      }, delay)
    );
  }

  function sourcePreparationStageResponseIsValid(
    stages: SourcePreparationStages,
    scanID: string,
    preparationID: string
  ) {
    const counts = [stages.queued, stages.cached, stages.inspecting, stages.catalogue_ready, stages.failed];
    return stages.preparation?.id === preparationID &&
      stages.preparation.scan_id === scanID &&
      (stages.projection_state === 'refreshing' || stages.projection_state === 'clean') &&
      counts.every((count) => Number.isSafeInteger(count) && count >= 0);
  }

  async function refreshSourcePreparationStages(
    source: SourceBinding,
    scanID: string,
    preparationID: string,
    key: string,
    generation: number
  ) {
    if (!sourcePreparationStageScopeIsCurrent(source.id, scanID, preparationID, source.revision, source.authority_revision) ||
        sourcePreparationStageControllers.has(source.id)) return;
    const controller = new AbortController();
    sourcePreparationStageControllers.set(source.id, controller);
    try {
      const stages = await getSourcePreparationStages(
        source.id,
        preparationID,
        fetch,
        { signal: controller.signal }
      );
      if (!sourcePreparationStageRequestIsCurrent(source.id, scanID, preparationID, source.revision, source.authority_revision, key, generation, controller)) return;
      if (!sourcePreparationStageResponseIsValid(stages, scanID, preparationID)) {
        throw new Error('invalid source preparation stage response');
      }
      if (stages.projection_state === 'refreshing') {
        replaceSourcePreparationStageState(source.id, { state: 'refreshing', stages });
        scheduleSourcePreparationStagePoll(source, scanID, preparationID, key, generation);
      } else {
        sourcePreparationStagePollAttempts.delete(source.id);
        stopSourcePreparationStageTimer(source.id);
        replaceSourcePreparationStageState(source.id, { state: 'clean', stages });
      }
    } catch {
      if (!sourcePreparationStageRequestIsCurrent(source.id, scanID, preparationID, source.revision, source.authority_revision, key, generation, controller)) return;
      stopSourcePreparationStageTimer(source.id);
      if (sourcePreparationStageScopeIsCurrent(source.id, scanID, preparationID, source.revision, source.authority_revision)) {
        sourcePreparationStageKeys.set(source.id, sourcePreparationStageKey(auth.session.id, source, scanID, preparationID));
      }
      replaceSourcePreparationStageState(source.id, { state: 'unavailable' });
    } finally {
      if (sourcePreparationStageControllers.get(source.id) === controller) {
        sourcePreparationStageControllers.delete(source.id);
      }
    }
  }

  function synchronizeSourcePreparationStageRequests(sessionID: string) {
    if (!sourcePreparationStageMounted || sourcePreparationStagePollingDisposed || sourcePreparationStageReloading) return;
    // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Function-local working collection; publish the computed result rather than reactive intermediate mutations.
    const desired = new Set<string>();
    for (const source of preparableSources) {
      const scan = source.latest_scan;
      const preparation = sourcePreparations[source.id];
      if (!scan || scan.state !== 'completed' || !preparation || preparation.scan_id !== scan.id) continue;
      desired.add(source.id);
      if (sourcePreparationStageMutationPending[source.id]) continue;
      const key = sourcePreparationStageKey(sessionID, source, scan.id, preparation.id);
      if (sourcePreparationStageKeys.get(source.id) === key) {
        if (sourcePreparationStageStates[source.id]?.state === 'refreshing' &&
            !sourcePreparationStagePollTimers.has(source.id) &&
            !sourcePreparationStageControllers.has(source.id)) {
          const generation = sourcePreparationStageRequestGenerations.get(source.id) ?? 0;
          scheduleSourcePreparationStagePoll(source, scan.id, preparation.id, key, generation);
        }
        continue;
      }
      const generation = invalidateSourcePreparationStage(source.id, { state: 'loading' });
      sourcePreparationStageKeys.set(source.id, key);
      void refreshSourcePreparationStages(source, scan.id, preparation.id, key, generation);
    }
    for (const sourceID of [...sourcePreparationStageKeys.keys()]) {
      if (desired.has(sourceID)) continue;
      invalidateSourcePreparationStage(sourceID);
    }
  }

  function sourceScanIsCurrent(source: SourceBinding) {
    const current = sources.find((item) => item.id === source.id);
    return current?.latest_scan?.id === source.latest_scan?.id;
  }

  function removePreparationActivity(sourceID: string) {
    invalidatePreparationRequests(sourceID);
    stopPreparationPolling(sourceID);
    invalidateSourcePreparationStage(sourceID);
    setSourcePreparationStageMutationPending(sourceID, false);
    const next = { ...sourcePreparations };
    delete next[sourceID];
    sourcePreparations = next;
    replaceSourcePreparationActivityState(sourceID, null);
    setPreparationStarting(sourceID, false);
    setPreparationAction(sourceID);
    replacePreparationError(sourceID);
  }

  function schedulePreparationPoll(
    source: SourceBinding,
    preparation: SourcePreparation,
    generation = preparationRequestGenerations.get(source.id) ?? 0
  ) {
    stopPreparationPolling(source.id);
    if (
      !preparationIsActive(preparation) ||
      !preparationRequestIsCurrent(source.id, generation) ||
      !sourceScanIsCurrent(source)
    ) {
      return;
    }
    preparationPollTimers.set(
      source.id,
      setTimeout(() => void refreshPreparation(source, preparation.id, generation), 1500)
    );
  }

  async function refreshPreparation(source: SourceBinding, preparationID: string, generation: number) {
    try {
      const preparation = await getSourcePreparation(source.id, preparationID);
      if (
        !preparationRequestIsCurrent(source.id, generation) ||
        !sourceScanIsCurrent(source) ||
        sourcePreparations[source.id]?.id !== preparationID
      ) {
        return;
      }
      replacePreparation(source.id, preparation);
      replacePreparationError(source.id);
      schedulePreparationPoll(source, preparation, generation);
    } catch (error) {
      if (!preparationRequestIsCurrent(source.id, generation) || !sourceScanIsCurrent(source)) return;
      stopPreparationPolling(source.id);
      replaceSourcePreparationActivityState(source.id, { state: 'unavailable' });
      replacePreparationError(
        source.id,
        error instanceof APIError && error.code === 'source_not_found'
          ? 'Preparation status is no longer available. Refresh sources before preparing again.'
          : 'Preparation status could not be refreshed. Refresh sources before retrying.'
      );
    }
  }

  async function restorePreparationActivity(source: SourceBinding) {
    stopPreparationPolling(source.id);
    const generation = invalidatePreparationRequests(source.id);
    // A source refresh supersedes any in-flight browser action. Clear its
    // presentation flags here; the durable server status below remains the
    // authority if that earlier request committed after the refresh began.
    setPreparationStarting(source.id, false);
    setPreparationAction(source.id);
    if (!permissionsFor(source).canMaterialize) {
      removePreparationActivity(source.id);
      return;
    }
    if (source.latest_scan?.state !== 'completed') {
      removePreparationActivity(source.id);
      return;
    }
    const currentPreparation = sourcePreparations[source.id];
    if (currentPreparation && currentPreparation.scan_id !== source.latest_scan.id) {
      const next = { ...sourcePreparations };
      delete next[source.id];
      sourcePreparations = next;
    }
    replaceSourcePreparationActivityState(source.id, { state: 'loading' });
    try {
      const preparation = await getLatestSourcePreparation(source.id);
      if (!preparationRequestIsCurrent(source.id, generation) || !sourceScanIsCurrent(source)) return;
      if (preparation.scan_id !== source.latest_scan.id) {
        const next = { ...sourcePreparations };
        delete next[source.id];
        sourcePreparations = next;
        replaceSourcePreparationActivityState(source.id, { state: 'none' });
        return;
      }
      replacePreparation(source.id, preparation);
      schedulePreparationPoll(source, preparation, generation);
    } catch (error) {
      if (!preparationRequestIsCurrent(source.id, generation) || !sourceScanIsCurrent(source)) return;
      // No activity is the ordinary pre-preparation state. Other failures stay
      // local to this optional recovery read and do not hide the source card.
      if (error instanceof APIError && error.code === 'source_not_found') {
        const next = { ...sourcePreparations };
        delete next[source.id];
        sourcePreparations = next;
        replaceSourcePreparationActivityState(source.id, { state: 'none' });
      } else {
        replaceSourcePreparationActivityState(source.id, { state: 'unavailable' });
        replacePreparationError(source.id, 'Preparation activity could not be restored. Refresh sources to retry.');
      }
    }
  }

  function preparationStartError(error: unknown) {
    if (error instanceof APIError && (error.code === 'source_conflict' || error.code === 'source_not_found')) {
      return 'The discovery snapshot is no longer current. Rediscover this source, then try preparation again.';
    }
    if (error instanceof APIError && error.code === 'source_forbidden') {
      return 'Your current source access does not permit preparing these photos.';
    }
    return 'Selected photos could not be queued for preparation. Retry after refreshing this source.';
  }

  async function prepareAll(source: SourceBinding) {
    const scan = source.latest_scan;
    if (
      !scan ||
      scan.state !== 'completed' ||
      !permissionsFor(source).canMaterialize ||
      startingPreparationSourceIDs[source.id] ||
      preparationActionBySourceID[source.id]
    ) {
      return;
    }
    stopPreparationPolling(source.id);
    setSourcePreparationStageMutationPending(source.id, true);
    invalidateSourcePreparationStage(source.id, { state: 'loading' });
    const generation = invalidatePreparationRequests(source.id);
    setPreparationStarting(source.id, true);
    replaceSourcePreparationActivityState(source.id, { state: 'loading' });
    replacePreparationError(source.id);
    sourceMessage = '';
    sourceError = '';
    try {
      const result = await startSourcePreparation(source.id, scan.id, auth.csrf_token);
      if (!preparationRequestIsCurrent(source.id, generation) || !sourceScanIsCurrent(source)) return;
      replacePreparation(source.id, result.preparation);
      setSourcePreparationStageMutationPending(source.id, false);
      sourceMessage = result.created
        ? 'Preparation was scheduled for the selected source photos.'
        : 'The existing preparation for this discovery snapshot is shown below.';
      schedulePreparationPoll(source, result.preparation, generation);
    } catch (error) {
      if (!preparationRequestIsCurrent(source.id, generation) || !sourceScanIsCurrent(source)) return;
      replaceSourcePreparationActivityState(source.id, { state: 'unavailable' });
      retainUnavailableSourcePreparationStage(source.id);
      replaceSourcePreparationStageState(source.id, { state: 'unavailable' });
      setSourcePreparationStageMutationPending(source.id, false);
      sourceError = preparationStartError(error);
    } finally {
      if (preparationRequestIsCurrent(source.id, generation)) setPreparationStarting(source.id, false);
    }
  }

  async function updatePreparation(source: SourceBinding, action: 'cancel' | 'retry') {
    const preparation = sourcePreparations[source.id];
    if (!preparation || preparationActionBySourceID[source.id]) return;
    stopPreparationPolling(source.id);
    setSourcePreparationStageMutationPending(source.id, true);
    invalidateSourcePreparationStage(source.id, { state: 'loading' });
    const generation = invalidatePreparationRequests(source.id);
    setPreparationAction(source.id, action);
    replaceSourcePreparationActivityState(source.id, { state: 'loading' });
    replacePreparationError(source.id);
    sourceMessage = '';
    sourceError = '';
    try {
      const updated =
        action === 'cancel'
          ? await cancelSourcePreparation(source.id, preparation.id, auth.csrf_token)
          : await retrySourcePreparation(source.id, preparation.id, auth.csrf_token);
      if (!preparationRequestIsCurrent(source.id, generation) || !sourceScanIsCurrent(source)) return;
      replacePreparation(source.id, updated);
      setSourcePreparationStageMutationPending(source.id, false);
      sourceMessage =
        action === 'cancel'
          ? 'The preparation was cancelled. Already queued work may continue independently.'
          : 'Preparation was queued again for the current discovery snapshot.';
      schedulePreparationPoll(source, updated, generation);
    } catch (error) {
      if (!preparationRequestIsCurrent(source.id, generation) || !sourceScanIsCurrent(source)) return;
      replaceSourcePreparationActivityState(source.id, { state: 'unavailable' });
      retainUnavailableSourcePreparationStage(source.id);
      replaceSourcePreparationStageState(source.id, { state: 'unavailable' });
      setSourcePreparationStageMutationPending(source.id, false);
      sourceError =
        error instanceof APIError && (error.code === 'source_conflict' || error.code === 'source_not_found')
          ? 'This preparation no longer matches the current discovery. Rediscover the source, then try again.'
          : `Preparation could not be ${action === 'cancel' ? 'cancelled' : 'retried'}. Refresh sources before retrying.`;
    } finally {
      if (preparationRequestIsCurrent(source.id, generation)) setPreparationAction(source.id);
    }
  }

  onMount(() => {
    preparationPollingDisposed = false;
    sourcePreparationStagePollingDisposed = false;
    sourcePreparationStageMounted = true;
    if (nextcloudEnabled) void loadConnectors();
    if (sourceEnabled) void loadSources();
    if (sourceEnabled && auth.user.system_role === 'admin') void loadLocalRoots();
    return () => {
      preparationPollingDisposed = true;
      if (sourceRefreshTimer) clearTimeout(sourceRefreshTimer);
      stopAllPreparationPolling();
      sourcePreparationStageMounted = false;
      sourcePreparationStagePollingDisposed = true;
      stopAllSourcePreparationStagePolling();
    };
  });

  $effect(() => {
    const sessionID = auth.session.id;
    const visibleSources = preparableSources;
    const currentPreparations = sourcePreparations;
    const mutationPending = sourcePreparationStageMutationPending;
    if (!visibleSources || !currentPreparations || !mutationPending) return;
    synchronizeSourcePreparationStageRequests(sessionID);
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
      const disconnectedSources = sources.filter(
        (item) => item.kind === 'nextcloud_dav' && item.connector_account_id === connector.id
      );
      connectors = connectors.filter((item) => item.id !== connector.id);
      sources = sources.filter(
        (item) => item.kind !== 'nextcloud_dav' || item.connector_account_id !== connector.id
      );
      for (const source of disconnectedSources) removePreparationActivity(source.id);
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
    if (preparationPollingDisposed || sourceError || sourceRefreshAttempts >= 60 ||
      !sources.some((source) => !source.latest_scan || source.latest_scan.state === 'running')) return;
    sourceRefreshAttempts += 1;
    sourceRefreshTimer = setTimeout(() => void loadSources(), 2_000);
  }

  async function loadSources() {
    if (loadingSources || preparationPollingDisposed) return;
    loadingSources = true;
    sourcePreparationStageReloading = true;
    stopAllSourcePreparationStagePolling();
    sourceError = '';
    for (const source of sources) {
      if (source.latest_scan?.state === 'completed' && permissionsFor(source).canMaterialize) {
        replaceSourcePreparationActivityState(source.id, { state: 'loading' });
      }
    }
    try {
      const loadedSources = (await listSources()).sources;
      const loadedIDs = new Set(loadedSources.map((source) => source.id));
      for (const sourceID of Object.keys(sourcePreparations)) {
        if (!loadedIDs.has(sourceID)) removePreparationActivity(sourceID);
      }
      for (const sourceID of Object.keys(sourcePreparationActivityStates)) {
        if (!loadedIDs.has(sourceID)) replaceSourcePreparationActivityState(sourceID, null);
      }
      sources = loadedSources;
      await Promise.all(loadedSources.map((source) => restorePreparationActivity(source)));
    } catch {
      for (const source of sources) {
        if (source.latest_scan?.state === 'completed' && permissionsFor(source).canMaterialize) {
          replaceSourcePreparationActivityState(source.id, { state: 'unavailable' });
          if (sourcePreparations[source.id]?.scan_id === source.latest_scan.id) {
            retainUnavailableSourcePreparationStage(source.id);
            replaceSourcePreparationStageState(source.id, { state: 'unavailable' });
          }
        }
      }
      sourceError = 'Sources could not be loaded.';
    } finally {
      loadingSources = false;
      sourcePreparationStageReloading = false;
      synchronizeSourcePreparationStageRequests(auth.session.id);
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
        ? 'Folder added. Discovery and photo preparation will start automatically.'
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
        ? 'Local folder added. Discovery and photo preparation will start automatically.'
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
      const existingPreparation = sourcePreparations[source.id];
      if (existingPreparation && existingPreparation.scan_id !== scan.id) {
        removePreparationActivity(source.id);
      }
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
      removePreparationActivity(source.id);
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
  {#if sourceEnabled && preparableSources.length > 0}
    <PreparationActivitySummary
      sources={preparableSources}
      sourcePreparationStates={sourcePreparationActivityStates}
      sourcePreparationStageStates={sourcePreparationStageStates}
    />
  {/if}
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
                {#if source.latest_scan?.state === 'completed' && permissionsFor(source).canMaterialize}
                  {#if startingPreparationSourceIDs[source.id]}
                    <button class="primary-action" type="button" disabled>Scheduling preparation…</button>
                  {:else if !sourcePreparations[source.id]}
                    <button class="primary-action" type="button" onclick={() => prepareAll(source)} disabled={removingSourceID !== '' || preparationActionBySourceID[source.id] !== undefined}>
                      Retry scheduling
                    </button>
                  {/if}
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
              {#if startingPreparationSourceIDs[source.id] || sourcePreparations[source.id]}
                <section class="source-preparation-panel" aria-label="Source preparation activity" aria-live="polite">
                  {#if startingPreparationSourceIDs[source.id]}
                    <div class="source-preparation-heading">
                      <div>
                        <span class="eyebrow">Source preparation</span>
                        <h3>Scheduling selected photos</h3>
                      </div>
                    </div>
                    <p class="settings-note">Creating the durable preparation activity. This does not upload or alter your originals.</p>
                  {:else if sourcePreparations[source.id]}
                    {@const preparation = sourcePreparations[source.id]}
                    <div class="source-preparation-heading">
                      <div>
                        <span class="eyebrow">Source preparation</span>
                        <h3>{preparationStateLabel(preparation)}</h3>
                      </div>
                      {#if preparationIsActive(preparation)}
                        <span class="source-preparation-state">Live progress</span>
                      {/if}
                    </div>
                    <dl class="source-preparation-counts">
                      <div><dt>Eligible</dt><dd>{preparation.eligible_count}</dd></div>
                      <div><dt>Processed</dt><dd>{preparation.processed_count}</dd></div>
                      <div><dt>Enqueued</dt><dd>{preparation.enqueued_count}</dd></div>
                      <div><dt>Replayed</dt><dd>{preparation.replayed_count}</dd></div>
                      <div><dt>Skipped</dt><dd>{preparation.skipped_count}</dd></div>
                    </dl>
                    {#if preparation.state === 'enqueued'}
                      <p class="settings-note">Every selected photo has been accounted for. The counters distinguish newly enqueued work from exact replay; inspection and gallery previews may still be processing.</p>
                    {:else if preparation.state === 'failed'}
                      <p class="settings-note">Preparation stopped before every eligible photo was processed. Retry uses this completed discovery snapshot when it is still current.</p>
                    {:else if preparation.state === 'cancelled'}
                      <p class="settings-note">Preparation was stopped. Retry uses this completed discovery snapshot when it is still current.</p>
                    {:else}
                      <p class="settings-note">Preparation creates durable requests for selected photos. Individual-file preparation remains available for exceptions.</p>
                    {/if}
                    {@const stageState = sourcePreparationStageStates[source.id]}
                    <section class="source-preparation-stage-evidence" aria-labelledby={`source-preparation-stages-${source.id}`} aria-live="polite">
                      <h4 id={`source-preparation-stages-${source.id}`}>Current stage evidence</h4>
                      {#if !stageState || stageState.state === 'loading' || ((stageState.state === 'clean' || stageState.state === 'refreshing') && stageState.stages.preparation.id !== preparation.id)}
                        <p class="settings-note" role="status">Loading current stage evidence…</p>
                      {:else if stageState.state === 'unavailable'}
                        <p class="settings-note" role="status">Current stage evidence is unavailable. Refresh this source to retry.</p>
                      {:else if stageState.state === 'refreshing'}
                        <p class="settings-note" role="status">Current stage evidence is being recalculated; counts are temporarily withheld and do not indicate readiness.</p>
                      {:else}
                        <dl class="source-preparation-stage-counts">
                          <div><dt>Queued</dt><dd>{stageState.stages.queued}</dd></div>
                          <div><dt>Cached</dt><dd>{stageState.stages.cached}</dd></div>
                          <div><dt>Inspecting</dt><dd>{stageState.stages.inspecting}</dd></div>
                          <div><dt>Catalogue-ready</dt><dd>{stageState.stages.catalogue_ready}</dd></div>
                          <div><dt>Failed</dt><dd>{stageState.stages.failed}</dd></div>
                        </dl>
                        <p class="settings-note">These evidence counts can overlap; they are not a percentage, total, or final-readiness measure. Catalogue-ready means current metadata and source visibility for ordinary browsing, not that its previews are ready.</p>
                      {/if}
                    </section>
                    {#if preparationErrorBySourceID[source.id]}
                      <p class="form-message error" role="alert">{preparationErrorBySourceID[source.id]}</p>
                    {/if}
                    <div class="source-preparation-actions">
                      {#if preparationIsActive(preparation)}
                        <button class="secondary-action" type="button" onclick={() => updatePreparation(source, 'cancel')} disabled={preparationActionBySourceID[source.id] !== undefined || removingSourceID !== ''}>
                          {preparationActionBySourceID[source.id] === 'cancel' ? 'Cancelling…' : 'Cancel preparation'}
                        </button>
                      {:else if preparation.state === 'failed' || preparation.state === 'cancelled'}
                        <button class="secondary-action" type="button" onclick={() => updatePreparation(source, 'retry')} disabled={preparationActionBySourceID[source.id] !== undefined || removingSourceID !== ''}>
                          {preparationActionBySourceID[source.id] === 'retry' ? 'Retrying…' : 'Retry preparation'}
                        </button>
                      {/if}
                    </div>
                  {/if}
                </section>
              {/if}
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

  .source-preparation-panel {
    display: grid;
    grid-column: 1 / -1;
    gap: 11px;
    padding: 13px;
    border: 1px solid var(--line);
    border-radius: 10px;
    background: color-mix(in srgb, var(--purple-soft) 24%, var(--paper));
  }

  .source-preparation-heading {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }

  .source-preparation-heading > div {
    display: grid;
    gap: 3px;
  }

  .source-preparation-heading h3 {
    margin: 0;
    font-family: Georgia, 'Times New Roman', serif;
    font-size: 16px;
    font-weight: 500;
  }

  .source-preparation-state {
    padding: 5px 8px;
    border-radius: 999px;
    color: var(--purple-deep);
    background: var(--purple-soft);
    font-size: 8px;
    font-weight: 800;
    letter-spacing: 0.04em;
    text-transform: uppercase;
  }

  .source-preparation-counts {
    display: grid;
    grid-template-columns: repeat(5, minmax(0, 1fr));
    gap: 8px;
    margin: 0;
  }

  .source-preparation-counts > div {
    display: grid;
    gap: 3px;
    min-width: 0;
    padding: 8px;
    border: 1px solid var(--line);
    border-radius: 8px;
    background: color-mix(in srgb, var(--paper) 78%, transparent);
  }

  .source-preparation-counts dt {
    color: var(--ink-faint);
    font-size: 8px;
    font-weight: 700;
    text-transform: uppercase;
  }

  .source-preparation-counts dd {
    margin: 0;
    color: var(--ink);
    font-size: 12px;
    font-weight: 800;
  }

  .source-preparation-stage-evidence {
    display: grid;
    gap: 7px;
    padding-top: 10px;
    border-top: 1px solid var(--line);
  }

  .source-preparation-stage-evidence h4 {
    margin: 0;
    color: var(--ink-soft);
    font-size: 11px;
    font-weight: 700;
  }

  .source-preparation-stage-counts {
    display: grid;
    grid-template-columns: repeat(5, minmax(0, 1fr));
    gap: 7px;
    margin: 0;
  }

  .source-preparation-stage-counts > div {
    display: grid;
    gap: 3px;
    min-width: 0;
    padding: 7px;
    border: 1px solid var(--line);
    border-radius: 7px;
  }

  .source-preparation-stage-counts dt {
    color: var(--ink-faint);
    font-size: 8px;
    font-weight: 700;
    text-transform: uppercase;
  }

  .source-preparation-stage-counts dd {
    margin: 0;
    color: var(--ink);
    font-size: 12px;
    font-weight: 800;
  }

  .source-preparation-panel .settings-note {
    margin: 0;
  }

  .source-preparation-actions {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }

  @media (max-width: 620px) {
    .source-preparation-heading {
      align-items: flex-start;
      flex-direction: column;
    }

    .source-preparation-counts {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }

    .source-preparation-stage-counts {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }
  }
</style>
