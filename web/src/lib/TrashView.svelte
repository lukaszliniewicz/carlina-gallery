<script lang="ts">
  import { onDestroy, onMount } from 'svelte';

  import { type Fetcher } from './auth';
  import {
    createManagedPurgeIdempotencyKey,
    createManagedPurgeConfirmation,
    executeManagedPurge,
    getManagedPurgeStatus,
    ManagedPurgeError,
    managedPurgeErrorMessage,
    scheduleManagedPurgePoll as scheduleManagedPurgeTimer,
    type ManagedPurgeConfirmationInput,
    type ManagedPurgeStatus
  } from './managed-purge';
  import {
    getRetentionHold,
    getRetentionPolicy,
    isRetentionConflict,
    retentionErrorMessage,
    retentionStateLabel,
    setRetentionHold,
    setRetentionPolicy,
    type RetentionHoldStatus,
    type RetentionPolicyStatus
  } from './retention';
  import {
    getSourceMutationStatus,
    isSourceMutationConflict,
    sourceMutationErrorMessage,
    updateSourceMutation,
    type SourceMutationLifecycleState,
    type SourceMutationStatus
  } from './source-mutation';
  import {
    getTrash,
    trashErrorMessage,
    type TrashItem,
    type TrashLifecycleState
  } from './trash';
  import { pollSourceMutationStatuses } from './source-mutation-polling';

  let {
    libraryIDs = [],
    ownerLibraries = [],
    ownerLibraryIDs = [],
    retentionPolicyEnabled = false,
    managedPurgeEnabled = false,
    enabled = true,
    csrfToken,
    fetcher = fetch,
    oncataloginvalidate = () => {}
  }: {
    libraryIDs?: string[];
    ownerLibraries?: Array<{ library_id: string; library_name: string }>;
    ownerLibraryIDs?: string[];
    retentionPolicyEnabled?: boolean;
    managedPurgeEnabled?: boolean;
    enabled?: boolean;
    csrfToken: string;
    fetcher?: Fetcher;
    oncataloginvalidate?: () => void;
  } = $props();

  type LoadState = 'idle' | 'loading' | 'ready' | 'error';
  type StatusState = 'idle' | 'loading' | 'ready' | 'error' | 'conflict';
  type RestoreState = 'idle' | 'confirming' | 'saving' | 'error';
  type RetentionState = 'idle' | 'loading' | 'ready' | 'error' | 'conflict';
  type PolicyState = 'idle' | 'loading' | 'ready' | 'saving' | 'error' | 'conflict';
  type HoldActionState = 'idle' | 'saving' | 'error';
  type PurgeActionState = 'idle' | 'confirming' | 'saving' | 'error';

  let loadState = $state<LoadState>('idle');
  let items = $state<TrashItem[]>([]);
  let nextCursor = $state('');
  let message = $state('');
  let listController: AbortController | null = null;
  let selectedItem = $state<TrashItem | null>(null);
  let selectedStatus = $state<SourceMutationStatus | null>(null);
  let statusState = $state<StatusState>('idle');
  let statusMessage = $state('');
  let restoreState = $state<RestoreState>('idle');
  let restoreMessage = $state('');
  let retentionStatus = $state<RetentionHoldStatus | null>(null);
  let retentionStatusState = $state<RetentionState>('idle');
  let retentionStatusMessage = $state('');
  let holdActionState = $state<HoldActionState>('idle');
  let holdActionMessage = $state('');
  let purgeActionState = $state<PurgeActionState>('idle');
  let purgeAcknowledgement = $state('');
  let purgeMessage = $state('');
  let purgeCommandToken = $state<string | null>(null);
  let purgeCommandIdempotencyKey = $state<string | null>(null);
  let purgeCommandAssetID = $state('');
  let purgeTracker = $state<ManagedPurgeStatus | null>(null);
  let purgeTrackerMessage = $state('');
  let purgeTerminalMessage = $state('');
  let purgeTerminalKind = $state<'success' | 'error' | ''>('');
  let policies = $state<Record<string, RetentionPolicyStatus>>({});
  let policyStates = $state<Record<string, PolicyState>>({});
  let policyMessages = $state<Record<string, string>>({});
  let selectionController: AbortController | null = null;
  let selectionGeneration = 0;
  let purgeConfirmationController: AbortController | null = null;
  let purgePollController: AbortController | null = null;
  let purgePollTimer: ReturnType<typeof setTimeout> | null = null;
  let purgePollAssetID = '';
  let purgePollGeneration = 0;
  let mounted = false;

  onMount(() => {
    mounted = true;
    if (enabled) {
      void loadTrash(true);
      if (retentionPolicyEnabled) void loadRetentionPolicies();
    }
  });

  onDestroy(() => {
    mounted = false;
    listController?.abort();
    selectionGeneration += 1;
    selectionController?.abort();
    purgeConfirmationController?.abort();
    stopManagedPurgePolling();
  });

  async function loadTrash(reset: boolean, preserveSelectedAssetID?: string) {
    if (!enabled || (!reset && (loadState === 'loading' || !nextCursor))) return;
    const requestedCursor = reset ? undefined : nextCursor;
    const controller = beginListRequest();
    if (reset) {
      items = [];
      nextCursor = '';
    }
    message = '';
    try {
      const page = await getTrash(
        { libraryIDs, limit: 60, cursor: requestedCursor },
        fetcher,
        controller.signal
      );
      if (!isCurrentListRequest(controller)) return;
      const nextItems = reset ? page.items : [...items, ...page.items];
      items = nextItems;
      nextCursor = page.next_cursor ?? '';
      loadState = 'ready';
      if (reset && preserveSelectedAssetID) {
        const refreshedSelection = nextItems.find((item) => item.asset_id === preserveSelectedAssetID);
        if (!refreshedSelection) {
          clearSelection(true);
        } else if (selectedItem?.current_revision_id !== refreshedSelection.current_revision_id) {
          selectItem(refreshedSelection);
        } else {
          selectedItem = refreshedSelection;
          if (retentionPolicyEnabled && selectionController) {
            void loadSelectedRetentionStatus(refreshedSelection, selectionGeneration, selectionController);
          }
        }
      }
    } catch (error) {
      if (!isCurrentListRequest(controller)) return;
      loadState = 'error';
      message = trashErrorMessage(error);
    }
  }

  function beginListRequest() {
    listController?.abort();
    const controller = new AbortController();
    listController = controller;
    loadState = 'loading';
    return controller;
  }

  function isCurrentListRequest(controller: AbortController) {
    return mounted && !controller.signal.aborted && listController === controller;
  }

  function resetTrashPage() {
    clearSelection();
    nextCursor = '';
    loadState = 'idle';
    void loadTrash(true);
  }

  function clearSelection(keepPurgePolling = false) {
    selectionGeneration += 1;
    selectionController?.abort();
    selectionController = null;
    selectedItem = null;
    selectedStatus = null;
    statusState = 'idle';
    statusMessage = '';
    restoreState = 'idle';
    restoreMessage = '';
    retentionStatus = null;
    retentionStatusState = 'idle';
    retentionStatusMessage = '';
    holdActionState = 'idle';
    holdActionMessage = '';
    purgeConfirmationController?.abort();
    purgeConfirmationController = null;
    if (!keepPurgePolling) stopManagedPurgePolling();
    purgeActionState = 'idle';
    purgeAcknowledgement = '';
    purgeMessage = '';
    clearManagedPurgeCommand();
  }

  function clearManagedPurgeCommand() {
    purgeCommandToken = null;
    purgeCommandIdempotencyKey = null;
    purgeCommandAssetID = '';
  }

  function refreshTrashAfterRetentionMutation() {
    const preserveSelectedAssetID = selectedItem?.asset_id;
    reloadTrashProjection(preserveSelectedAssetID);
  }

  function refreshTrashAfterPurge(assetID: string) {
    reloadTrashProjection(assetID);
  }

  function reloadTrashProjection(preserveSelectedAssetID?: string) {
    if (preserveSelectedAssetID) clearSelection();
    oncataloginvalidate();
    void loadTrash(true, preserveSelectedAssetID);
  }

  function selectItem(item: TrashItem) {
    selectionController?.abort();
    stopManagedPurgePolling();
    selectionGeneration += 1;
    const generation = selectionGeneration;
    const controller = new AbortController();
    selectionController = controller;
    selectedItem = item;
    selectedStatus = null;
    statusState = 'loading';
    statusMessage = 'Loading the current status…';
    restoreState = 'idle';
    restoreMessage = '';
    retentionStatus = null;
    retentionStatusState = retentionPolicyEnabled ? 'loading' : 'idle';
    retentionStatusMessage = '';
    holdActionState = 'idle';
    holdActionMessage = '';
    void loadSelectedStatus(item, generation, controller);
    if (retentionPolicyEnabled) void loadSelectedRetentionStatus(item, generation, controller);
    if (purgeTracker && (purgeTracker.state === 'pending' || purgeTracker.state === 'reconcile_required')) {
      startManagedPurgePolling(purgeTracker.asset_id, purgeTracker);
    }
  }

  async function loadRetentionPolicies() {
    if (!retentionPolicyEnabled) return;
    await Promise.all(ownerLibraries.map(async (library) => {
      policyStates[library.library_id] = 'loading';
      policyMessages[library.library_id] = '';
      try {
        const policy = await getRetentionPolicy(library.library_id, fetcher);
        if (!mounted || !retentionPolicyEnabled) return;
        policies[library.library_id] = policy;
        policyStates[library.library_id] = 'ready';
      } catch (error) {
        if (!mounted) return;
        policyStates[library.library_id] = isRetentionConflict(error) ? 'conflict' : 'error';
        policyMessages[library.library_id] = retentionErrorMessage(error);
      }
    }));
  }

  async function toggleRetentionPolicy(libraryID: string) {
    const policy = policies[libraryID];
    if (!retentionPolicyEnabled || !policy || !isOwnerLibrary(libraryID) || policyStates[libraryID] !== 'ready') return;
    policyStates[libraryID] = 'saving';
    policyMessages[libraryID] = '';
    try {
      const updated = await setRetentionPolicy(libraryID, policy.generation, !policy.enabled, csrfToken, { fetcher });
      if (!mounted || !retentionPolicyEnabled) return;
      policies[libraryID] = updated;
      policyStates[libraryID] = 'ready';
      refreshTrashAfterRetentionMutation();
    } catch (error) {
      if (!mounted) return;
      policyStates[libraryID] = isRetentionConflict(error) ? 'conflict' : 'error';
      policyMessages[libraryID] = retentionErrorMessage(error);
    }
  }

  async function loadSelectedStatus(item: TrashItem, generation: number, controller: AbortController) {
    try {
      const status = await getSourceMutationStatus(item.asset_id, fetcher, controller.signal);
      if (!isCurrentSelection(item, generation, controller)) return;
      if (status.current_revision_id !== item.current_revision_id) {
        statusState = 'conflict';
        statusMessage = 'This Trash item changed. Reload its current status before restoring it.';
        return;
      }
      selectedStatus = status;
      statusState = 'ready';
      statusMessage = '';
      if (sourceMutationPending(status)) {
        await pollSelectedStatus(item, generation, controller, undefined);
      }
    } catch (error) {
      if (!isCurrentSelection(item, generation, controller)) return;
      statusState = isSourceMutationConflict(error) ? 'conflict' : 'error';
      statusMessage = isSourceMutationConflict(error)
        ? 'This Trash item changed. Reload its current status before restoring it.'
        : sourceMutationErrorMessage(error);
    }
  }

  async function loadSelectedRetentionStatus(item: TrashItem, generation: number, controller: AbortController) {
    try {
      const status = await getRetentionHold(item.asset_id, fetcher, controller.signal);
      if (!isCurrentSelection(item, generation, controller)) return;
      retentionStatus = status;
      retentionStatusState = 'ready';
      retentionStatusMessage = '';
    } catch (error) {
      if (!isCurrentSelection(item, generation, controller)) return;
      retentionStatusState = isRetentionConflict(error) ? 'conflict' : 'error';
      retentionStatusMessage = retentionErrorMessage(error);
    }
  }

  function isCurrentSelection(item: TrashItem, generation: number, controller: AbortController) {
    return mounted && !controller.signal.aborted && selectionController === controller &&
      selectionGeneration === generation && selectedItem?.asset_id === item.asset_id;
  }

  async function pollSelectedStatus(
    item: TrashItem,
    generation: number,
    controller: AbortController,
    operation: 'restore' | undefined
  ) {
    const result = await pollSourceMutationStatuses(item.asset_id, controller.signal, {
      fetcher,
      onStatus: (status) => {
        if (!isCurrentSelection(item, generation, controller)) return;
        if (status.current_revision_id !== item.current_revision_id) {
          statusState = 'conflict';
          statusMessage = 'This Trash item changed. Reload its current status before restoring it.';
          return;
        }
        selectedStatus = status;
        statusState = 'ready';
        statusMessage = sourceMutationPending(status) ? pendingStatusMessage(status) : terminalStatusMessage(status);
      }
    });
    if (!isCurrentSelection(item, generation, controller)) return;
    if (result.kind === 'timeout') {
      statusState = 'error';
      statusMessage = operation === 'restore'
        ? 'Restoration is still being processed. Reload status to check again.'
        : 'This status is still being processed. Reload status to check again.';
      return;
    }
    if (result.kind === 'aborted') return;
    // Any terminal lifecycle transition advances the Trash epoch. Refresh the
    // metadata projection whether this poll followed our restore command or a
    // previously pending trash request selected from the list.
    oncataloginvalidate();
    resetTrashPage();
  }

  function beginRestoreConfirmation() {
    if (!canRestore()) return;
    restoreState = 'confirming';
    restoreMessage = '';
  }

  function cancelRestoreConfirmation() {
    if (restoreState === 'saving') return;
    restoreState = 'idle';
    restoreMessage = '';
  }

  async function commitRestore() {
    const item = selectedItem;
    const status = selectedStatus;
    if (!item || !status || !canRestore() || restoreState !== 'confirming') return;
    restoreState = 'saving';
    restoreMessage = 'Restoring…';
    const generation = selectionGeneration;
    const controller = selectionController ?? new AbortController();
    try {
      const updated = await updateSourceMutation(item.asset_id, {
        expected_revision_id: status.current_revision_id,
        expected_generation: status.generation,
        operation: 'restore'
      }, csrfToken, { fetcher, signal: controller.signal });
      if (!isCurrentSelection(item, generation, controller)) return;
      selectedStatus = updated;
      restoreState = 'idle';
      restoreMessage = updated.replayed ? 'The previous restore was safely replayed.' : 'Restore requested; status is revalidated as it completes.';
      oncataloginvalidate();
      if (sourceMutationPending(updated)) {
        statusMessage = pendingStatusMessage(updated);
        await pollSelectedStatus(item, generation, controller, 'restore');
      } else {
        resetTrashPage();
      }
    } catch (error) {
      if (!isCurrentSelection(item, generation, controller)) return;
      if (isSourceMutationConflict(error)) {
        restoreState = 'error';
        restoreMessage = 'This Trash item changed elsewhere. Reloading its current status…';
        await reloadSelectedStatus(item);
      } else {
        restoreState = 'error';
        restoreMessage = sourceMutationErrorMessage(error);
      }
    }
  }

  async function reloadSelectedStatus(item: TrashItem) {
    selectItem(item);
  }

  async function reloadSelectedRetentionStatus(item: TrashItem) {
    const generation = selectionGeneration;
    const controller = selectionController;
    if (!controller) return;
    retentionStatusState = 'loading';
    retentionStatusMessage = '';
    await loadSelectedRetentionStatus(item, generation, controller);
  }

  async function toggleRetentionHold() {
    const item = selectedItem;
    const sourceStatus = selectedStatus;
    const holdStatus = retentionStatus;
    const controller = selectionController;
    if (!item || !sourceStatus || !holdStatus || !controller || !canManageRetentionHold()) return;
    holdActionState = 'saving';
    holdActionMessage = '';
    try {
      const updated = await setRetentionHold(
        item.asset_id,
        sourceStatus.current_revision_id,
        holdStatus.generation,
        holdStatus.held ? 'release' : 'apply',
        csrfToken,
        { fetcher, signal: controller.signal }
      );
      if (!isCurrentSelection(item, selectionGeneration, controller)) return;
      retentionStatus = updated;
      holdActionState = 'idle';
      holdActionMessage = 'Retention status updated.';
      refreshTrashAfterRetentionMutation();
    } catch (error) {
      if (!isCurrentSelection(item, selectionGeneration, controller)) return;
      holdActionState = 'error';
      holdActionMessage = retentionErrorMessage(error);
      if (isRetentionConflict(error)) await reloadSelectedRetentionStatus(item);
    }
  }

  function beginManagedPurgeConfirmation() {
    if (!canManagePurge()) return;
    clearManagedPurgeCommand();
    purgeActionState = 'confirming';
    purgeAcknowledgement = '';
    purgeMessage = '';
    purgeTerminalMessage = '';
    purgeTerminalKind = '';
  }

  function cancelManagedPurgeConfirmation() {
    if (purgeActionState === 'saving') return;
    purgeConfirmationController?.abort();
    purgeConfirmationController = null;
    purgeActionState = 'idle';
    purgeAcknowledgement = '';
    purgeMessage = '';
    clearManagedPurgeCommand();
  }

  function canManagePurge() {
    const item = selectedItem;
    const sourceStatus = selectedStatus;
    const holdStatus = retentionStatus;
    const policy = item ? policies[item.library_id] : undefined;
    return managedPurgeEnabled && retentionPolicyEnabled && item !== null && isOwnerLibrary(item.library_id) &&
      item.retention_state === 'retention_eligible' &&
      sourceStatus !== null && statusState === 'ready' && sourceStatus.lifecycle_state === 'trashed' &&
      sourceStatus.current_revision_id === item.current_revision_id && Number.isSafeInteger(sourceStatus.generation) &&
      policy?.enabled === true && policy.generation >= 0 && Number.isSafeInteger(policy.generation) &&
      holdStatus !== null && retentionStatusState === 'ready' && holdStatus.held === false &&
      holdStatus.retention_state === 'retention_eligible' && Number.isSafeInteger(holdStatus.generation) &&
      restoreState === 'idle' && holdActionState === 'idle';
  }

  async function commitManagedPurge() {
    const item = selectedItem;
    const sourceStatus = selectedStatus;
    const holdStatus = retentionStatus;
    const policy = item ? policies[item.library_id] : undefined;
    const controller = new AbortController();
    const generation = selectionGeneration;
    if (!item || !sourceStatus || !holdStatus || !policy || purgeActionState !== 'confirming' ||
        purgeAcknowledgement !== 'PURGE' || !canManagePurge()) return;
    purgeConfirmationController?.abort();
    purgeConfirmationController = controller;
    purgeActionState = 'saving';
    purgeMessage = 'Preparing permanent deletion…';
    const input: ManagedPurgeConfirmationInput = {
      expected_revision_id: sourceStatus.current_revision_id,
      expected_lifecycle_generation: sourceStatus.generation,
      expected_policy_generation: policy.generation,
      expected_hold_generation: holdStatus.generation
    };
    try {
      const confirmation = await createManagedPurgeConfirmation(item.asset_id, input, csrfToken, { fetcher, signal: controller.signal });
      if (!isCurrentPurgeConfirmation(item, generation, controller)) return;
      if (!canManagePurge()) {
        purgeActionState = 'error';
        purgeMessage = 'This item changed elsewhere. Reload its current status before trying again.';
        return;
      }
      const idempotencyKey = createManagedPurgeIdempotencyKey();
      purgeCommandToken = confirmation.confirmation_token;
      purgeCommandIdempotencyKey = idempotencyKey;
      purgeCommandAssetID = item.asset_id;
      await runManagedPurgeCommand(item, generation, controller);
    } catch (error) {
      if (!isCurrentPurgeConfirmation(item, generation, controller)) return;
      purgeActionState = 'error';
      purgeMessage = managedPurgeErrorMessage(error);
      clearManagedPurgeCommand();
    } finally {
      if (purgeConfirmationController === controller) purgeConfirmationController = null;
    }
  }

  async function retryManagedPurgeCommand() {
    const item = selectedItem;
    const token = purgeCommandToken;
    const idempotencyKey = purgeCommandIdempotencyKey;
    if (!item || !token || !idempotencyKey || purgeCommandAssetID !== item.asset_id || purgeActionState !== 'error') return;
    const controller = new AbortController();
    const generation = selectionGeneration;
    purgeConfirmationController?.abort();
    purgeConfirmationController = controller;
    if (!canManagePurge()) {
      try {
        const status = await getManagedPurgeStatus(item.asset_id, fetcher, controller.signal);
        if (!isCurrentPurgeConfirmation(item, generation, controller)) return;
        clearManagedPurgeCommand();
        handleManagedPurgeStatus(status, item.asset_id, false);
      } catch (error) {
        if (!isCurrentPurgeConfirmation(item, generation, controller)) return;
        purgeMessage = managedPurgeErrorMessage(error);
      } finally {
        if (purgeConfirmationController === controller) purgeConfirmationController = null;
      }
      return;
    }
    await runManagedPurgeCommand(item, generation, controller);
    if (purgeConfirmationController === controller) purgeConfirmationController = null;
  }

  async function runManagedPurgeCommand(item: TrashItem, generation: number, controller: AbortController) {
    const token = purgeCommandToken;
    const idempotencyKey = purgeCommandIdempotencyKey;
    if (!token || !idempotencyKey || purgeCommandAssetID !== item.asset_id) return;
    purgeActionState = 'saving';
    purgeMessage = 'Permanently deleting…';
    try {
      const updated = await executeManagedPurge(item.asset_id, token, csrfToken, {
        fetcher,
        signal: controller.signal,
        idempotencyKey
      });
      if (!isCurrentPurgeConfirmation(item, generation, controller)) return;
      clearManagedPurgeCommand();
      purgeActionState = 'idle';
      purgeAcknowledgement = '';
      purgeMessage = '';
      refreshTrashAfterPurge(item.asset_id);
      handleManagedPurgeStatus(updated, item.asset_id, true);
    } catch (error) {
      if (!isCurrentPurgeConfirmation(item, generation, controller)) return;
      purgeActionState = 'error';
      purgeMessage = managedPurgeErrorMessage(error);
      if (isDefinitiveManagedPurgeFailure(error)) clearManagedPurgeCommand();
    }
  }

  function isDefinitiveManagedPurgeFailure(error: unknown) {
    return error instanceof ManagedPurgeError && [400, 401, 403, 404, 409].includes(error.status);
  }

  function isCurrentPurgeConfirmation(item: TrashItem, generation: number, controller: AbortController) {
    return mounted && !controller.signal.aborted && purgeConfirmationController === controller &&
      selectionGeneration === generation && selectedItem?.asset_id === item.asset_id;
  }

  function handleManagedPurgeStatus(status: ManagedPurgeStatus, assetID: string, projectionRefreshed: boolean) {
    purgeTrackerMessage = '';
    if (status.state === 'pending' || status.state === 'reconcile_required') {
      purgeTracker = status;
      startManagedPurgePolling(assetID, status);
      return;
    }
    purgeTracker = null;
    stopManagedPurgePolling();
    if (status.state === 'completed') {
      purgeTerminalKind = 'success';
      purgeTerminalMessage = 'Permanent deletion completed. The catalog and audit tombstone remain; backups may retain copies separately, and derivatives or cache may be reclaimed separately.';
      return;
    }
    if (status.state === 'rolled_back') {
      purgeTerminalKind = 'error';
      purgeTerminalMessage = 'Permanent deletion was rolled back. The item remains available for recovery.';
      if (!projectionRefreshed) refreshTrashAfterPurge(assetID);
    }
  }

  function startManagedPurgePolling(assetID: string, status: ManagedPurgeStatus) {
    stopManagedPurgePolling();
    if (status.state !== 'pending' && status.state !== 'reconcile_required') return;
    const generation = purgePollGeneration;
    const controller = new AbortController();
    purgePollController = controller;
    purgePollAssetID = assetID;
    scheduleManagedPurgePoll(assetID, generation, controller);
  }

  function scheduleManagedPurgePoll(assetID: string, generation: number, controller: AbortController) {
    if (!isCurrentPurgePoll(assetID, generation, controller)) return;
    if (purgePollTimer) globalThis.clearTimeout(purgePollTimer);
    purgePollTimer = scheduleManagedPurgeTimer(() => {
      purgePollTimer = null;
      if (isCurrentPurgePoll(assetID, generation, controller)) void pollManagedPurge(assetID, generation, controller);
    });
  }

  async function pollManagedPurge(assetID: string, generation: number, controller: AbortController) {
    try {
      const status = await getManagedPurgeStatus(assetID, fetcher, controller.signal);
      if (!isCurrentPurgePoll(assetID, generation, controller)) return;
      handleManagedPurgeStatus(status, assetID, false);
    } catch (error) {
      if (!isCurrentPurgePoll(assetID, generation, controller)) return;
      if (error instanceof DOMException && error.name === 'AbortError') return;
      purgeTrackerMessage = 'Permanent deletion status is temporarily unavailable.';
      scheduleManagedPurgePoll(assetID, generation, controller);
    }
  }

  function isCurrentPurgePoll(assetID: string, generation: number, controller: AbortController) {
    return mounted && !controller.signal.aborted && purgePollController === controller && purgePollAssetID === assetID && purgePollGeneration === generation;
  }

  function stopManagedPurgePolling() {
    purgePollGeneration += 1;
    purgePollController?.abort();
    purgePollController = null;
    purgePollAssetID = '';
    if (purgePollTimer) globalThis.clearTimeout(purgePollTimer);
    purgePollTimer = null;
  }

  function canRestore() {
    return selectedStatus?.editable === true && selectedStatus.allowed_operations.includes('restore') && statusState === 'ready';
  }

  function isOwnerLibrary(libraryID: string) {
    return ownerLibraryIDs.includes(libraryID) || ownerLibraries.some((library) => library.library_id === libraryID);
  }

  function canManageRetentionHold() {
    const item = selectedItem;
    return retentionPolicyEnabled && item !== null && isOwnerLibrary(item.library_id) &&
      retentionStatusState === 'ready' && retentionStatus !== null &&
      statusState === 'ready' && selectedStatus !== null &&
      selectedStatus.current_revision_id === item.current_revision_id && holdActionState !== 'saving';
  }

  function sourceMutationPending(status: SourceMutationStatus) {
    return status.lifecycle_state === 'trash_pending' || status.lifecycle_state === 'restore_pending';
  }

  function pendingStatusMessage(status: SourceMutationStatus) {
    return status.lifecycle_state === 'trash_pending' ? 'Move to Trash is still being processed.' : 'Restore is still being processed.';
  }

  function terminalStatusMessage(status: SourceMutationStatus) {
    return status.lifecycle_state === 'trashed' ? 'This item remains in Trash.' : 'This item is active again.';
  }

  function stateLabel(state: TrashLifecycleState | SourceMutationLifecycleState) {
    if (state === 'active') return 'Active';
    if (state === 'trash_pending') return 'Move to Trash pending';
    if (state === 'restore_pending') return 'Restore pending';
    return 'In Trash';
  }

  function formatTrashedAt(value: string) {
    return new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(new Date(value));
  }

  function dimensions(item: TrashItem) {
    return item.width !== undefined && item.height !== undefined ? `${item.width} × ${item.height}` : '';
  }
</script>

<section class="trash-view" aria-labelledby="trash-title">
  <header class="page-heading">
    <div>
      <span class="eyebrow">Metadata-only recovery</span>
      <h1 id="trash-title">Trash</h1>
      <p>Items here are hidden from ordinary browsing. Restoration is revalidated when requested.</p>
      <p class="capture-date-help">External retention does not carry a Carlina recovery-window promise.</p>
    </div>
  </header>

  {#if retentionPolicyEnabled && ownerLibraries.length > 0}
    <section class="retention-policy-panel" aria-labelledby="retention-policy-title">
      <div>
        <span class="eyebrow">Managed retention</span>
        <h2 id="retention-policy-title">Eligibility policy</h2>
        <p>Managed items may be marked <q>eligible for a future separately confirmed purge request after 30 days</q>.</p>
      </div>
      <div class="retention-policy-list">
        {#each ownerLibraries as library (library.library_id)}
          {@const state = policyStates[library.library_id] ?? 'idle'}
          {@const policy = policies[library.library_id]}
          <div class="retention-policy-row">
            <strong>{library.library_name}</strong>
            {#if state === 'loading' || state === 'idle'}
              <span class="capture-date-help">Loading policy…</span>
            {:else if state === 'error' || state === 'conflict'}
              <span class="capture-date-status error" role="alert">{policyMessages[library.library_id]} <button class="secondary-action" type="button" onclick={() => void loadRetentionPolicies()}>Reload</button></span>
            {:else if policy}
              <button class="secondary-action" type="button" onclick={() => void toggleRetentionPolicy(library.library_id)} disabled={state === 'saving'}>
                {state === 'saving' ? 'Saving…' : policy.enabled ? 'Disable eligibility' : 'Enable eligibility'}
              </button>
            {/if}
          </div>
        {/each}
      </div>
    </section>
  {/if}

  {#if loadState === 'loading' && items.length === 0}
    <p class="capture-date-status" role="status" aria-live="polite">Loading Trash…</p>
  {:else if loadState === 'error' && items.length === 0}
    <p class="capture-date-status error" role="alert">{message} <button class="secondary-action" type="button" onclick={() => void loadTrash(true)}>Retry</button></p>
  {:else if loadState === 'ready' && items.length === 0}
    <p class="capture-date-help" role="status">Trash is empty.</p>
  {:else}
    <div class="trash-layout">
      <ol class="trash-list" aria-label="Items in Trash">
        {#each items as item (item.asset_id)}
          <li>
            <button
              class="trash-card"
              type="button"
              aria-pressed={selectedItem?.asset_id === item.asset_id}
              aria-controls={selectedItem?.asset_id === item.asset_id ? 'trash-item-status' : undefined}
              aria-expanded={selectedItem?.asset_id === item.asset_id ? true : undefined}
              onclick={() => selectItem(item)}
            >
              <span class="trash-card-title"><strong>{item.filename}</strong><span>{item.library_name}</span></span>
              <span class="trash-card-meta"><span>{formatTrashedAt(item.trashed_at)}</span>{#if dimensions(item)}<span>{dimensions(item)}</span>{/if}</span>
              <span class="trash-state">{stateLabel(item.lifecycle_state)}</span>
              {#if item.retention_state}<span class="trash-retention-state">{retentionStateLabel(item.retention_state)}</span>{/if}
            </button>
          </li>
        {/each}
      </ol>

      {#if selectedItem}
        <aside id="trash-item-status" class="source-mutation-panel" aria-label="Selected Trash item status">
          <h2>{selectedItem.filename}</h2>
          <p>{selectedItem.library_name} · {formatTrashedAt(selectedItem.trashed_at)}</p>
          {#if selectedItem.retention_state === 'external_retention'}
            <p class="capture-date-help">External retention does not carry a Carlina recovery-window promise.</p>
          {/if}
          {#if statusState === 'loading'}
            <p class="capture-date-status" role="status" aria-live="polite">Loading current status…</p>
          {:else if statusState === 'error' || statusState === 'conflict'}
            <p class="capture-date-status error" role="alert">{statusMessage} <button class="secondary-action" type="button" onclick={() => reloadSelectedStatus(selectedItem!)}>Reload status</button></p>
          {:else if selectedStatus}
            <p class="review-preference-current" role="status" aria-live="polite">{stateLabel(selectedStatus.lifecycle_state)} · Generation {selectedStatus.generation}</p>
            {#if retentionPolicyEnabled}
              {#if retentionStatusState === 'loading'}
                <p class="capture-date-status" role="status" aria-live="polite">Loading retention status…</p>
              {:else if retentionStatusState === 'error' || retentionStatusState === 'conflict'}
                <p class="capture-date-status error" role="alert">{retentionStatusMessage} <button class="secondary-action" type="button" onclick={() => void reloadSelectedRetentionStatus(selectedItem!)}>Reload retention status</button></p>
              {:else if retentionStatus}
                <p class="review-preference-current" role="status" aria-live="polite">Retention state: <span class="trash-retention-state">{retentionStateLabel(retentionStatus.retention_state)}</span></p>
                {#if retentionStatus.retention_state === 'external_retention'}
                  <p class="capture-date-help">An administrative hold can block only a future Carlina purge request. It cannot stop external Deleted Files expiration or promise a Carlina recovery window.</p>
                {/if}
                {#if isOwnerLibrary(selectedItem.library_id)}
                  <button class="secondary-action" type="button" onclick={() => void toggleRetentionHold()} disabled={!canManageRetentionHold()}>
                    {holdActionState === 'saving' ? 'Saving…' : retentionStatus.held ? 'Release administrative hold' : 'Place administrative hold'}
                  </button>
                  {#if holdActionMessage}<p class="capture-date-status" role="status" aria-live="polite">{holdActionMessage}</p>{/if}
                {/if}
              {/if}
            {/if}
            {#if canManagePurge() && purgeActionState === 'idle'}
              <button class="secondary-action purge-action" type="button" onclick={beginManagedPurgeConfirmation}>Permanently delete</button>
            {/if}
            {#if purgeActionState === 'confirming' || purgeActionState === 'saving'}
              <div class="source-mutation-confirmation purge-confirmation" aria-labelledby="managed-purge-confirm-title">
                <strong id="managed-purge-confirm-title">Permanently delete this item?</strong>
                <p>This irreversible action removes all Carlina-managed original versions. The catalog and audit tombstone remain; backups may retain copies separately, and derivatives or cache may be reclaimed separately. This does not control external copies.</p>
                <label for="managed-purge-acknowledgement">Type <strong>PURGE</strong> to confirm</label>
                <input id="managed-purge-acknowledgement" type="text" autocomplete="off" autocapitalize="characters" spellcheck="false" bind:value={purgeAcknowledgement} disabled={purgeActionState === 'saving'} aria-describedby="managed-purge-help" />
                <span id="managed-purge-help" class="capture-date-help">The confirmation is single-use and remains only in this page’s memory.</span>
                <div class="capture-date-actions">
                  <button class="secondary-action" type="button" onclick={cancelManagedPurgeConfirmation} disabled={purgeActionState === 'saving'}>Cancel</button>
                  <button class="primary-action" type="button" onclick={() => void commitManagedPurge()} disabled={purgeActionState === 'saving' || purgeAcknowledgement !== 'PURGE'}>{purgeActionState === 'saving' ? 'Permanently deleting…' : 'Permanently delete'}</button>
                </div>
                {#if purgeMessage}<p class="capture-date-status" role="status" aria-live="polite">{purgeMessage}</p>{/if}
              </div>
            {:else if purgeActionState === 'error'}
              <p class="capture-date-status error" role="alert">{purgeMessage} {#if purgeCommandToken && purgeCommandIdempotencyKey && purgeCommandAssetID === selectedItem.asset_id}<button class="secondary-action" type="button" onclick={() => void retryManagedPurgeCommand()}>Retry permanent deletion</button>{:else if canManagePurge()}<button class="secondary-action" type="button" onclick={beginManagedPurgeConfirmation}>Permanently delete</button>{/if}</p>
            {/if}
            {#if restoreState === 'confirming' || restoreState === 'saving'}
              <div class="source-mutation-confirmation" aria-labelledby="trash-restore-confirm-title">
                <strong id="trash-restore-confirm-title">Restore this item?</strong>
                <p>Restoration is revalidated when requested. Carlina does not promise a retention deadline or permanent availability.</p>
                <div class="capture-date-actions">
                  <button class="secondary-action" type="button" onclick={cancelRestoreConfirmation} disabled={restoreState === 'saving'}>Cancel</button>
                  <button class="primary-action" type="button" onclick={() => void commitRestore()} disabled={restoreState === 'saving'}>{restoreState === 'saving' ? 'Restoring…' : 'Confirm restore'}</button>
                </div>
              </div>
            {:else}
              {#if canRestore()}
                <button class="secondary-action" type="button" onclick={beginRestoreConfirmation}>Restore</button>
              {:else}
                <p class="capture-date-help">Restore is not available for this current status.</p>
              {/if}
            {/if}
            {#if statusMessage}<p class="capture-date-status" role="status" aria-live="polite">{statusMessage}</p>{/if}
            {#if restoreMessage}<p class="capture-date-status" role="status" aria-live="polite">{restoreMessage}</p>{/if}
          {/if}
        </aside>
      {/if}
    </div>
    {#if loadState === 'error'}
      <p class="capture-date-status error" role="alert">{message}</p>
    {/if}
    {#if nextCursor}
      <button class="secondary-action" type="button" onclick={() => void loadTrash(false)} disabled={loadState === 'loading'}>{loadState === 'loading' ? 'Loading…' : 'Load more'}</button>
    {/if}
  {/if}
  {#if purgeTracker}
    <section class="source-mutation-panel purge-status-panel" aria-live="polite" aria-label="Permanent deletion status">
      {#if purgeTracker.state === 'pending'}
        <h2>Permanent deletion in progress</h2>
        <p>Permanent deletion is being processed. The item may disappear from Trash while the durable operation completes.</p>
      {:else}
        <h2>Permanent deletion needs recovery</h2>
        <p>The permanent deletion operation needs recovery or reconciliation. No further action is available from this page.</p>
      {/if}
      {#if purgeTrackerMessage}<p class="capture-date-status error" role="alert">{purgeTrackerMessage}</p>{/if}
    </section>
  {/if}
  {#if purgeTerminalMessage}
    <p class="capture-date-status" class:error={purgeTerminalKind === 'error'} role="status" aria-live="polite">{purgeTerminalMessage}</p>
  {/if}
</section>

<style>
  .trash-view {
    display: grid;
    gap: 18px;
    width: min(1240px, 100%);
    margin: 0 auto;
  }

  .trash-view > .page-heading {
    margin-bottom: 12px;
  }

  .retention-policy-panel {
    display: grid;
    grid-template-columns: minmax(0, 1fr) minmax(280px, 1fr);
    gap: 16px;
    padding: 18px;
    border: 1px solid var(--line);
    border-radius: var(--radius-md);
    background: color-mix(in srgb, var(--paper-raised) 92%, transparent);
  }

  .retention-policy-panel h2 {
    margin: 3px 0 6px;
    font-family: Georgia, "Times New Roman", serif;
    font-size: 20px;
    font-weight: 500;
  }

  .retention-policy-panel p {
    margin: 0;
    color: var(--ink-soft);
    font-size: 11px;
    line-height: 1.5;
  }

  .retention-policy-list {
    display: grid;
    gap: 8px;
    align-content: start;
  }

  .retention-policy-row {
    display: flex;
    flex-wrap: wrap;
    gap: 8px 12px;
    align-items: center;
    justify-content: space-between;
    min-height: 38px;
    padding: 8px 10px;
    border: 1px solid var(--line);
    border-radius: var(--radius-sm);
  }

  .retention-policy-row strong {
    font-size: 11px;
  }

  .trash-layout {
    display: grid;
    grid-template-columns: minmax(0, 1fr) minmax(280px, 360px);
    gap: 18px;
    align-items: start;
  }

  .trash-list {
    display: grid;
    gap: 10px;
    min-width: 0;
    max-height: min(680px, calc(100vh - 270px));
    margin: 0;
    padding: 0 4px 4px 0;
    overflow: auto;
    list-style: none;
  }

  .trash-card {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto;
    gap: 9px 16px;
    width: 100%;
    min-height: 96px;
    padding: 16px 18px;
    border: 1px solid var(--line);
    border-radius: var(--radius-md);
    color: var(--ink);
    background: color-mix(in srgb, var(--paper-raised) 88%, transparent);
    box-shadow: 0 10px 28px rgba(61, 49, 55, 0.04);
    cursor: pointer;
    text-align: left;
    transition: border-color 140ms ease, background 140ms ease, transform 140ms ease;
  }

  .trash-card:hover {
    border-color: var(--line-strong);
    transform: translateY(-1px);
  }

  .trash-card[aria-pressed="true"] {
    border-color: color-mix(in srgb, var(--purple) 62%, var(--line-strong));
    background: color-mix(in srgb, var(--purple-soft) 52%, var(--paper-raised));
  }

  .trash-card-title,
  .trash-card-meta {
    display: grid;
    gap: 4px;
    min-width: 0;
  }

  .trash-card-title strong {
    overflow: hidden;
    font-size: 13px;
    font-weight: 750;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .trash-card-title span,
  .trash-card-meta span {
    overflow: hidden;
    color: var(--ink-soft);
    font-size: 10px;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .trash-card-meta {
    justify-items: end;
    text-align: right;
  }

  .trash-state {
    grid-column: 1 / -1;
    color: var(--purple-deep);
    font-size: 10px;
    font-weight: 750;
  }

  .trash-retention-state {
    display: inline-flex;
    grid-column: 1 / -1;
    width: fit-content;
    padding: 3px 7px;
    border-radius: 999px;
    color: var(--ink-soft);
    background: color-mix(in srgb, var(--line) 55%, transparent);
    font-size: 10px;
    font-weight: 750;
  }

  .source-mutation-panel {
    display: grid;
    gap: 13px;
    min-width: 0;
    padding: 20px;
    border: 1px solid var(--line);
    border-radius: var(--radius-md);
    background: color-mix(in srgb, var(--paper-raised) 92%, transparent);
    box-shadow: var(--shadow-soft);
  }

  .source-mutation-panel h2 {
    margin: 0;
    overflow: hidden;
    font-family: Georgia, "Times New Roman", serif;
    font-size: 21px;
    font-weight: 500;
    letter-spacing: -0.025em;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .source-mutation-panel > p {
    margin: 0;
    color: var(--ink-soft);
    font-size: 11px;
    line-height: 1.5;
  }

  .review-preference-current {
    padding: 10px 12px;
    border-radius: var(--radius-sm);
    color: var(--purple-deep) !important;
    background: color-mix(in srgb, var(--purple-soft) 55%, transparent);
    font-size: 11px !important;
    font-weight: 750;
  }

  .capture-date-actions {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
    align-items: center;
  }

  .source-mutation-confirmation {
    display: grid;
    gap: 10px;
    padding: 14px;
    border: 1px solid color-mix(in srgb, var(--purple) 28%, var(--line));
    border-radius: var(--radius-sm);
    background: color-mix(in srgb, var(--purple-soft) 32%, transparent);
  }

  .source-mutation-confirmation strong {
    font-size: 12px;
  }

  .source-mutation-confirmation p {
    margin: 0;
    color: var(--ink-soft);
    font-size: 11px;
    line-height: 1.5;
  }

  .capture-date-status,
  .capture-date-help {
    margin: 0;
    color: var(--ink-soft);
    font-size: 11px;
    line-height: 1.5;
  }

  .capture-date-status.error {
    padding: 11px 13px;
    border-radius: var(--radius-sm);
    color: var(--danger);
    background: rgba(174, 102, 94, 0.12);
  }

  .trash-view > .secondary-action {
    justify-self: start;
  }

  @media (max-width: 850px) {
    .retention-policy-panel {
      grid-template-columns: 1fr;
    }

    .trash-layout {
      grid-template-columns: 1fr;
    }

    .trash-list {
      max-height: none;
    }

    .source-mutation-panel {
      order: -1;
    }
  }

  @media (max-width: 620px) {
    .trash-view > .page-heading {
      margin-bottom: 6px;
    }

    .trash-card {
      grid-template-columns: minmax(0, 1fr) auto;
      padding: 14px;
    }

    .source-mutation-panel {
      padding: 16px;
      border-radius: var(--radius-sm);
    }

    .source-mutation-panel .primary-action,
    .source-mutation-panel .secondary-action,
    .source-mutation-confirmation .primary-action,
    .source-mutation-confirmation .secondary-action {
      flex: 1 1 140px;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .trash-card {
      transition: none;
    }
  }
</style>
