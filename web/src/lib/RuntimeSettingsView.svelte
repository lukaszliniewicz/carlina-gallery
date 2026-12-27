<script lang="ts">
  import { onDestroy, onMount, tick } from 'svelte';

  import { APIError, type AuthenticatedSession, type Fetcher } from './auth';
  import VisualAnalysisView from './VisualAnalysisView.svelte';
  import EmbeddingProfileSetup from './EmbeddingProfileSetup.svelte';
  import {
    activateRuntimeRevision,
    canReapplyConflictDraft,
    canViewRuntimeSettings,
    copyRuntimeDraft,
    connectRuntimeRevision,
    credentialActionExplanation,
    credentialActionOptions,
    endpointChangeNeedsCredentialAction,
    endpointIsEditable,
    getRuntimeRevision,
    getRuntimeStatus,
    initialRuntimeCredentialIssue,
    reapplyRuntimeDraft,
    runtimeDraftFromRevision,
    runtimeStagedRevisionFocusID,
    runtimeStageRequest,
    stageInitialRuntimeRevision,
    stageManagedCPURuntimeRevision,
    stageRuntimeRevision,
    stageVertexRuntimeProvider,
    stageEmbeddingRuntimeProvider,
    transitionRuntimeLatestDraft,
    validateRuntimeRevision,
    type RuntimeCredentialAction,
    type RuntimeDraft,
    type RuntimeInitialPreset,
    type RuntimeProvider,
    type RuntimeProviderDraft,
    type RuntimeRevision,
    type RuntimeStatus
  } from './runtime-settings';

  let {
    auth,
    runtimeSettingsEnabled,
    onopenlibraries
  }: { auth: AuthenticatedSession; runtimeSettingsEnabled: boolean; onopenlibraries?: () => void } = $props();

  let status = $state<RuntimeStatus | null>(null);
  let latestRevision = $state<RuntimeRevision | null>(null);
  let selectedRevision = $state<RuntimeRevision | null>(null);
  let draft = $state<RuntimeDraft | null>(null);
  let draftBaseline = $state('');
  let conflictDraft = $state<RuntimeDraft | null>(null);
  let conflictServerReloaded = $state(false);
  let credentialValues = $state<Record<string, string>>({});
  let credentialConfirmations = $state<Record<string, boolean>>({});
  // This stays entirely outside safe drafts and revision projections. It is
  // cleared after the request, but JavaScript cannot promise string zeroization.
  let initialCredential = $state('');
  let additionalVertexCredential = $state('');
  let analysisRefreshKey = $state(0);
  let initialPreset = $state<RuntimeInitialPreset>('siglip2_cpu');
  let manualCPUService = $state(false);
  const useManagedCPU = $derived(initialPreset === 'siglip2_cpu' && status?.managed_cpu === true && !manualCPUService);
  let advancedExpanded = $state(false);
  let loading = $state(false);
  let actionPending = $state('');
  let errorMessage = $state('');
  let actionMessage = $state('');
  let activationConfirmation = $state<'activate' | 'rollback' | ''>('');
  let connectionController: AbortController | undefined;
  let disposed = false;

  const isAdministrator = $derived(
    canViewRuntimeSettings(auth.user.system_role, runtimeSettingsEnabled)
  );
  const editingLocked = $derived(loading || Boolean(actionPending));
  const canAddVertex = $derived(Boolean(latestRevision && !latestRevision.providers.some((provider) => provider.kind === 'vertex')));
  const draftIsDirty = $derived(
    Boolean(
      draft &&
        (JSON.stringify(draft) !== draftBaseline ||
          Object.values(credentialValues).some((value) => value.length > 0))
    )
  );
  const selectedIsActive = $derived(
    Boolean(selectedRevision && status?.active_revision_id === selectedRevision.revision_id)
  );
  const selectedCanActivate = $derived(
    Boolean(
      selectedRevision &&
        status?.adapter_available &&
        selectedRevision.adapter_available &&
        selectedRevision.validation.status === 'ok' &&
        selectedRevision.validation.validation_id
    )
  );
  const canStageInitialProfile = $derived(
    Boolean(status && !status.latest_revision_id && status.revisions.length === 0)
  );
  const stageIssue = $derived.by(() => {
    if (!status || !latestRevision || !draft) return '';
    if (conflictDraft && !conflictServerReloaded) {
      return 'Reload the server version successfully before staging again; your safe draft is preserved for reapplication.';
    }
    if (!draftIsDirty) return 'Make a safe edit before staging a successor revision.';
    for (const provider of draft.providers) {
      if (
        (provider.credential_action === 'rotate' || provider.credential_action === 'clear') &&
        !credentialConfirmations[provider.key]
      ) {
        return 'Confirm each credential rotation or clear before staging.';
      }
    }
    try {
      runtimeStageRequest(status, latestRevision, draft, credentialValues);
      return '';
    } catch (error) {
      return error instanceof Error ? error.message : 'The draft cannot be staged.';
    }
  });

  onMount(() => {
    if (isAdministrator) void loadLatest(true);
  });
  onDestroy(() => { disposed = true; connectionController?.abort(); });

  async function loadLatest(replaceDraft: boolean): Promise<boolean> {
    if (!isAdministrator || loading) return false;
    loading = true;
    errorMessage = '';
    try {
      const nextStatus = await getRuntimeStatus();
      status = nextStatus;
      if (!nextStatus.latest_revision_id) {
        latestRevision = null;
        selectedRevision = null;
        if (replaceDraft) resetDraft(null);
        return true;
      }
      const nextRevision = await getRuntimeRevision(nextStatus.latest_revision_id);
      const reapplyAvailable = adoptLatestRevision(nextRevision, replaceDraft);
      selectedRevision = nextRevision;
      if (reapplyAvailable) {
        actionMessage = 'The latest server version is loaded. Reapply your safe edits if they are still wanted.';
      }
      return true;
    } catch (error) {
      errorMessage = messageFor(error, 'Runtime settings could not be loaded.');
      return false;
    } finally {
      // A refresh can discover that another administrator staged the first
      // revision. Do not leave a now-hidden credential in component state.
      initialCredential = '';
      loading = false;
    }
  }

  async function selectRevision(revisionID: string) {
    if (!isAdministrator || editingLocked) return;
    actionPending = `read-${revisionID}`;
    errorMessage = '';
    try {
      selectedRevision = await getRuntimeRevision(revisionID);
      activationConfirmation = '';
      await focus('runtime-revision-title');
    } catch (error) {
      errorMessage = messageFor(error, 'That runtime revision could not be loaded.');
      await focus('runtime-error');
    } finally {
      actionPending = '';
    }
  }

  function resetDraft(revision: RuntimeRevision | null) {
    draft = revision ? runtimeDraftFromRevision(revision) : null;
    draftBaseline = draft ? JSON.stringify(draft) : '';
    credentialValues = {};
    credentialConfirmations = {};
  }

  function adoptLatestRevision(nextRevision: RuntimeRevision, forceBaseline = false): boolean {
    const transition = transitionRuntimeLatestDraft(
      nextRevision,
      latestRevision,
      draft,
      draftIsDirty,
      conflictDraft,
      forceBaseline
    );
    latestRevision = nextRevision;
    if (!transition.adopt_latest) return false;

    draft = transition.next_draft;
    draftBaseline = transition.next_draft_baseline;
    credentialValues = {};
    credentialConfirmations = {};
    conflictDraft = transition.preserved_conflict_draft;
    conflictServerReloaded = transition.conflict_server_reloaded;
    return transition.conflict_server_reloaded;
  }

  function updateProvider(
    key: string,
    patch: Partial<Omit<RuntimeProviderDraft, 'key' | 'credential_action'>>
  ) {
    if (!draft || editingLocked) return;
    draft = {
      ...draft,
      providers: draft.providers.map((provider) =>
        provider.key === key ? { ...provider, ...patch } : provider
      )
    };
  }

  function updateCredentialAction(key: string, action: RuntimeCredentialAction) {
    if (!draft || editingLocked) return;
    draft = {
      ...draft,
      providers: draft.providers.map((provider) =>
        provider.key === key ? { ...provider, credential_action: action } : provider
      )
    };
    // Do not carry a value across an action change. It remains write-only input,
    // and JavaScript cannot guarantee string zeroization after this reference drops.
    credentialValues = { ...credentialValues, [key]: '' };
    credentialConfirmations = { ...credentialConfirmations, [key]: false };
  }

  function updateCredentialValue(key: string, event: Event) {
    if (editingLocked) return;
    const input = event.currentTarget as HTMLInputElement;
    credentialValues = { ...credentialValues, [key]: input.value };
  }

  function updateNumber(key: string, event: Event) {
    if (editingLocked) return;
    const input = event.currentTarget as HTMLInputElement;
    updateProvider(key, { max_image_bytes: input.valueAsNumber });
  }

  function updateText(key: string, field: 'display_name' | 'endpoint' | 'request_timeout', event: Event) {
    if (editingLocked) return;
    const input = event.currentTarget as HTMLInputElement;
    updateProvider(key, { [field]: input.value });
  }

  function updateCredentialConfirmation(key: string, event: Event) {
    if (editingLocked) return;
    const input = event.currentTarget as HTMLInputElement;
    credentialConfirmations = { ...credentialConfirmations, [key]: input.checked };
  }

  async function stage(event: SubmitEvent) {
    event.preventDefault();
    if (!status || !latestRevision || !draft || editingLocked || stageIssue) {
      if (stageIssue) {
        errorMessage = stageIssue;
        await focus('runtime-error');
      }
      return;
    }
    const safeDraft = copyRuntimeDraft(draft);
    const submittedCredentials = { ...credentialValues };
    actionPending = 'stage';
    errorMessage = '';
    actionMessage = '';
    try {
      const staged = await stageRuntimeRevision(
        status,
        latestRevision,
        safeDraft,
        submittedCredentials,
        auth.csrf_token
      );
      latestRevision = staged;
      selectedRevision = staged;
      resetDraft(staged);
      conflictDraft = null;
      conflictServerReloaded = false;
      actionMessage = `Revision ${staged.creation_sequence} is staged. Validate it against the current build before activation.`;
      try {
        await refreshStatus(staged.revision_id);
      } catch {
        errorMessage = 'The successor revision was staged, but its refreshed safe status is unavailable. Use Refresh status before validating.';
        await focus('runtime-error');
        return;
      }
      advancedExpanded = true;
      await focus(runtimeStagedRevisionFocusID);
    } catch (error) {
      if (error instanceof APIError && error.status === 409) {
        conflictDraft = safeDraft;
        conflictServerReloaded = false;
        errorMessage = 'The server version changed. Your safe draft is preserved below.';
        await focus('runtime-conflict');
      } else {
        errorMessage = messageFor(error, 'The successor revision could not be staged.');
        await focus('runtime-error');
      }
    } finally {
      // Values never enter the draft, status or safe revision projection. Clear
      // browser input after every submitted request; this does not promise JS
      // engine string zeroization.
      credentialValues = {};
      actionPending = '';
    }
  }

  function updateInitialCredential(event: Event) {
    if (editingLocked) return;
    initialCredential = (event.currentTarget as HTMLInputElement).value;
  }

  function chooseInitialPreset(preset: RuntimeInitialPreset) {
    if (editingLocked) return;
    initialPreset = preset;
    manualCPUService = false;
    initialCredential = '';
    errorMessage = '';
  }

  function createConnectionScope() {
    const userID = auth.user.id;
    const sessionID = auth.session.id;
    const csrfToken = auth.csrf_token;
    connectionController?.abort();
    const controller = new AbortController();
    connectionController = controller;
    const deadline = setTimeout(() => controller.abort(), 150_000);
    const current = () => !disposed && auth.user.id === userID && auth.session.id === sessionID && auth.csrf_token === csrfToken;
    const fetcher: Fetcher = (input, options) => current() && !controller.signal.aborted
      ? fetch(input, { ...options, signal: controller.signal })
      : Promise.reject(new DOMException('The connection request is no longer current.', 'AbortError'));
    return { csrfToken, current, fetcher, close: () => { clearTimeout(deadline); controller.abort(); } };
  }

  async function connectStagedProfile(revision: RuntimeRevision, generation: number, scope: ReturnType<typeof createConnectionScope>) {
    try {
      await connectRuntimeRevision(revision.revision_id, generation, scope.csrfToken, scope.fetcher);
      if (!scope.current()) return;
      await refreshStatus(revision.revision_id);
      if (!scope.current()) return;
      analysisRefreshKey++;
      actionMessage = 'The provider is connected. Choose a library and build its search index when you are ready.';
    } catch (error) {
      if (scope.current()) await refreshStatus(revision.revision_id).catch(() => {});
      throw error;
    }
  }

  async function retryInitialConnection() {
    if (!status || !selectedRevision || editingLocked || status.activation_generation !== 0 ||
      selectedRevision.revision_id !== status.latest_revision_id || !status.adapter_available) return;
    const revision = selectedRevision;
    const generation = status.activation_generation;
    const scope = createConnectionScope();
    actionPending = 'connect';
    errorMessage = '';
    actionMessage = '';
    try {
      await connectStagedProfile(revision, generation, scope);
      if (!scope.current()) return;
      await focus('runtime-action-status');
    } catch (error) {
      if (!scope.current()) return;
      errorMessage = messageFor(error, 'The service could not be connected. Check that it is running with the matching key, then try again.');
      await focus('runtime-error');
    } finally {
      scope.close();
      actionPending = '';
    }
  }

  async function stageInitialProfile(event: SubmitEvent) {
    event.preventDefault();
    if (!canStageInitialProfile || editingLocked) return;
    const submittedPreset = initialPreset;
    const submittedCredential = initialCredential;
    const managed = useManagedCPU;
    const issue = managed ? '' : initialRuntimeCredentialIssue(submittedPreset, submittedCredential);
    if (issue) {
      errorMessage = issue;
      await focus('runtime-error');
      return;
    }
    const scope = createConnectionScope();
    actionPending = 'initial';
    errorMessage = '';
    actionMessage = '';
    try {
      const generation = status?.activation_generation ?? 0;
      const staged = managed
        ? await stageManagedCPURuntimeRevision(scope.csrfToken, scope.fetcher)
        : await stageInitialRuntimeRevision(submittedPreset, submittedCredential, scope.csrfToken, scope.fetcher);
      if (!scope.current()) return;
      initialCredential = '';
      latestRevision = staged;
      selectedRevision = staged;
      resetDraft(staged);
      conflictDraft = null;
      conflictServerReloaded = false;
      actionMessage = `Provider profile ${staged.creation_sequence} is saved.`;
      if (status?.adapter_available && staged.adapter_available) {
        await connectStagedProfile(staged, generation, scope);
        if (!scope.current()) return;
        await focus('runtime-action-status');
        return;
      }
      try {
        await refreshStatus(staged.revision_id);
      } catch {
        errorMessage = 'The initial profile was staged, but its refreshed safe status is unavailable. Use Refresh status before validating.';
        await focus('runtime-error');
        return;
      }
      advancedExpanded = true;
      await focus(runtimeStagedRevisionFocusID);
    } catch (error) {
      if (!scope.current()) return;
      if (!latestRevision) {
        status = null;
        await loadLatest(true);
      }
      errorMessage = messageFor(error, 'The provider could not be connected. If its profile was saved, check the service and retry below.');
      await focus('runtime-error');
    } finally {
      // Values never enter the draft, status or safe revision projection. Clear
      // the browser input after every submitted request; this does not promise
      // JavaScript engine string zeroization.
      initialCredential = '';
      scope.close();
      actionPending = '';
    }
  }

  async function readVertexFile(event: Event, additional: boolean) {
    const input = event.currentTarget as HTMLInputElement;
    const file = input.files?.[0];
    if (!file) return;
    try {
      if (file.size < 2 || file.size > 16_368) throw new Error('Choose a service-account JSON file smaller than 16 KB.');
      const value = await file.text();
      const parsed: unknown = JSON.parse(value);
      if (typeof parsed !== 'object' || parsed === null || !('type' in parsed) || parsed.type !== 'service_account') throw new Error('Choose a Google Cloud service-account JSON file.');
      if (additional) additionalVertexCredential = value; else initialCredential = value;
      errorMessage = ''; actionMessage = 'Service-account file loaded. Its contents will be stored securely when you connect.';
    } catch { errorMessage = 'The service-account file could not be loaded. Choose a valid JSON file smaller than 16 KB.'; }
    finally { input.value = ''; }
  }

  async function addVertex(event: SubmitEvent) {
    event.preventDefault();
    if (!canAddVertex || !latestRevision || !status || editingLocked) return;
    const scope = createConnectionScope(); const credential = additionalVertexCredential; const generation = status.activation_generation;
    actionPending = 'add-vertex'; errorMessage = ''; actionMessage = '';
    try {
      const staged = await stageVertexRuntimeProvider(generation, latestRevision.revision_id, credential, scope.csrfToken, scope.fetcher);
      if (!scope.current()) return;
      latestRevision = staged; selectedRevision = staged; resetDraft(staged); additionalVertexCredential = '';
      if (status.adapter_available && staged.adapter_available) await connectStagedProfile(staged, generation, scope);
      else await refreshStatus(staged.revision_id);
      if (scope.current()) { analysisRefreshKey++; actionMessage = 'Google Cloud was added. Your existing providers were kept.'; }
    } catch (error) {
      if (scope.current()) {
        errorMessage = messageFor(error, 'Google Cloud could not be added. Your active provider setup was kept.');
        try { await refreshStatus(); } catch { /* Keep the original safe connection error. */ }
      }
    }
    finally { additionalVertexCredential = ''; scope.close(); actionPending = ''; }
  }

  async function addEmbeddingProfile(definition: string, credential: string): Promise<boolean> {
    if (!latestRevision || !status || editingLocked || draftIsDirty) return false;
    const scope = createConnectionScope();
    const generation = status.activation_generation;
    actionPending = 'add-embedding'; errorMessage = ''; actionMessage = '';
    try {
      const staged = await stageEmbeddingRuntimeProvider(generation, latestRevision.revision_id, definition, credential, scope.csrfToken, scope.fetcher);
      if (!scope.current()) return false;
      latestRevision = staged; selectedRevision = staged; resetDraft(staged);
      advancedExpanded = true;
      actionMessage = 'The model profile was staged. Validate and activate this draft before building a library index.';
      try {
        const nextStatus = await getRuntimeStatus(scope.fetcher);
        if (!scope.current()) return false;
        status = nextStatus;
      } catch {
        if (scope.current()) errorMessage = 'The profile was staged, but its updated status could not be read. Refresh provider settings before continuing.';
      }
      return true;
    } catch (error) {
      if (scope.current()) errorMessage = messageFor(error, 'The model profile could not be staged. Your current provider setup is still active.');
      return false;
    } finally { scope.close(); if (scope.current()) actionPending = ''; }
  }

  async function refreshStatus(revisionID = selectedRevision?.revision_id ?? '') {
    if (loading) return;
    loading = true;
    try {
      const nextStatus = await getRuntimeStatus();
      status = nextStatus;
      let loadedLatest: RuntimeRevision | null = null;
      if (
        nextStatus.latest_revision_id &&
        (latestRevision?.revision_id !== nextStatus.latest_revision_id || !draft)
      ) {
        loadedLatest = await getRuntimeRevision(nextStatus.latest_revision_id);
        const nextRevision = loadedLatest;
        if (adoptLatestRevision(nextRevision)) {
          actionMessage = 'The latest server version is loaded. Reapply your safe edits if they are still wanted.';
        }
      }
      if (revisionID) {
        selectedRevision =
          loadedLatest?.revision_id === revisionID
            ? loadedLatest
            : await getRuntimeRevision(revisionID);
      }
    } finally {
      initialCredential = '';
      loading = false;
    }
  }

  async function reloadServerVersion() {
    if (editingLocked) return;
    actionPending = 'reload';
    conflictServerReloaded = false;
    errorMessage = '';
    try {
      if (!(await loadLatest(true))) {
        await focus('runtime-error');
        return;
      }
      actionMessage = 'The latest server version is loaded. Reapply your safe edits if they are still wanted.';
      await focus('runtime-action-status');
    } finally {
      actionPending = '';
    }
  }

  async function reapplyMyEdits() {
    if (
      editingLocked ||
      !latestRevision ||
      !conflictDraft ||
      !canReapplyConflictDraft(conflictServerReloaded, latestRevision, conflictDraft)
    ) {
      return;
    }
    draft = reapplyRuntimeDraft(latestRevision, conflictDraft);
    draftBaseline = JSON.stringify(runtimeDraftFromRevision(latestRevision));
    credentialConfirmations = {};
    conflictDraft = null;
    conflictServerReloaded = false;
    actionMessage = 'Your safe edits were reapplied to the latest server version. Enter any replacement credential again before staging.';
    await focus('runtime-editor-title');
  }

  async function validateSelectedRevision() {
    if (!selectedRevision || editingLocked) return;
    if (!selectedRevision.adapter_available || !status?.adapter_available) {
      errorMessage = trustedBinaryMessage;
      await focus('runtime-error');
      return;
    }
    actionPending = 'validate';
    errorMessage = '';
    actionMessage = '';
    try {
      const result = await validateRuntimeRevision(selectedRevision.revision_id, auth.csrf_token);
      try {
        await refreshStatus(selectedRevision.revision_id);
      } catch {
        errorMessage = 'Validation completed, but its refreshed safe status is unavailable. Use Refresh status before activation.';
        await focus('runtime-error');
        return;
      }
      if (result.status === 'ok') {
        actionMessage = `Revision ${selectedRevision.creation_sequence} validated successfully for the current build.`;
        await focus('runtime-action-status');
      }
    } catch (error) {
      if (error instanceof APIError && error.status === 422) {
        // The server records the failed current-build validation. Keep the staged
        // revision visible, refresh its safe status, and leave activation disabled.
        try {
          await refreshStatus(selectedRevision.revision_id);
        } catch {
          // Preserve the staged revision already on screen if the refresh is unavailable.
        }
        errorMessage = 'Validation failed for the current build. The staged revision remains available for correction, but cannot be activated.';
      } else {
        errorMessage = messageFor(error, 'The runtime revision could not be validated.');
      }
      await focus('runtime-error');
    } finally {
      actionPending = '';
    }
  }

  function requestActivation() {
    if (editingLocked || !selectedCanActivate || selectedIsActive) return;
    activationConfirmation = selectedRevision?.revision_id === status?.latest_revision_id ? 'activate' : 'rollback';
  }

  async function confirmActivation() {
    if (!selectedRevision || !status || !selectedCanActivate || !activationConfirmation || editingLocked) return;
    actionPending = 'activate';
    errorMessage = '';
    actionMessage = '';
    const isRollback = activationConfirmation === 'rollback';
    try {
      const result = await activateRuntimeRevision(
        {
          expected_activation_generation: status.activation_generation,
          revision_id: selectedRevision.revision_id,
          validation_id: selectedRevision.validation.validation_id!,
          reason: isRollback ? 'browser rollback activation' : 'browser activation'
        },
        auth.csrf_token
      );
      activationConfirmation = '';
      try {
        await refreshStatus(result.revision_id);
      } catch {
        errorMessage = `Activation created generation ${result.activation_generation}, but its refreshed safe status is unavailable. Use Refresh status before another action.`;
        await focus('runtime-error');
        return;
      }
      actionMessage = isRollback
        ? `Revision ${selectedRevision.creation_sequence} was activated as a rollback at new generation ${result.activation_generation}.`
        : `Revision ${selectedRevision.creation_sequence} is active at generation ${result.activation_generation}.`;
      analysisRefreshKey++;
      await focus('runtime-action-status');
    } catch (error) {
      errorMessage = messageFor(error, 'The runtime revision could not be activated.');
      await focus('runtime-error');
    } finally {
      actionPending = '';
    }
  }

  function selectedProviderDraft(provider: RuntimeProvider): RuntimeProviderDraft | undefined {
    return draft?.providers.find((candidate) => candidate.key === provider.key);
  }

  function hasConfirmedCredentialAction(provider: RuntimeProviderDraft): boolean {
    return (
      provider.credential_action !== 'rotate' &&
      provider.credential_action !== 'clear'
    ) || Boolean(credentialConfirmations[provider.key]);
  }

  function formatDate(value?: string) {
    if (!value) return 'Not recorded';
    const date = new Date(value);
    return Number.isNaN(date.getTime())
      ? 'Not recorded'
      : new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(date);
  }

  function formatBytes(value: number) {
    if (value < 1024) return `${value} B`;
    const units = ['KiB', 'MiB', 'GiB', 'TiB'];
    let amount = value / 1024;
    let unit = 0;
    while (amount >= 1024 && unit < units.length - 1) {
      amount /= 1024;
      unit += 1;
    }
    return `${amount >= 10 ? amount.toFixed(0) : amount.toFixed(1)} ${units[unit]}`;
  }

  function validationLabel(validation: RuntimeRevision['validation']) {
    if (validation.status === 'ok') return 'Validated for current build';
    if (validation.status === 'error') return 'Validation failed for current build';
    if (validation.status === 'adapter_unavailable') return 'Trusted build unavailable';
    return 'Not validated for current build';
  }

  function providerKindLabel(kind: RuntimeProvider['kind']) {
    const labels: Record<RuntimeProvider['kind'], string> = {
      openclip: 'OpenCLIP', llama_cpp: 'llama.cpp', vertex: 'Vertex', openai_multimodal: 'Multimodal embedding API'
    };
    return labels[kind];
  }

  function messageFor(error: unknown, fallback: string) {
    if (error instanceof APIError) {
      if (error.status === 503 && error.code === 'runtime_adapter_unavailable') return trustedBinaryMessage;
      if (error.status === 503) return 'Runtime settings are temporarily unavailable. Use the protected galleryd settings CLI for recovery.';
      if (error.status === 403) return 'This administrator action is no longer permitted. Sign in again if your access changed.';
      if (error.status === 409) return 'The server version changed. Reload it before trying again.';
    }
    return fallback;
  }

  async function focus(id: string) {
    await tick();
    document.getElementById(id)?.focus();
  }

  const trustedBinaryMessage =
    'A trusted compatible binary is required to validate or activate runtime settings. Status, editing and protected CLI recovery remain available.';
</script>

{#if !isAdministrator}
  <section class="runtime-settings-view" aria-labelledby="runtime-forbidden-title">
    <h1 id="runtime-forbidden-title">Runtime settings</h1>
    <p class="form-message error" role="alert">Runtime settings are available only to administrators.</p>
  </section>
{:else}
  <section class="runtime-settings-view" aria-labelledby="runtime-settings-title">
    <header class="settings-heading runtime-settings-heading">
      <div>
        <span class="eyebrow">Administration</span>
        <h1 id="runtime-settings-title" tabindex="-1">AI providers</h1>
        <p>Connect image search or visual analysis, then choose the photos to process. Your gallery works without AI.</p>
      </div>
      <button class="secondary-action" type="button" onclick={() => void loadLatest(false)} disabled={editingLocked}>
        {loading ? 'Refreshing…' : 'Refresh status'}
      </button>
    </header>

    {#if errorMessage}
      <p id="runtime-error" class="form-message error" role="alert" tabindex="-1">{errorMessage}</p>
    {/if}
    {#if actionMessage}
      <p id="runtime-action-status" class="form-message success" aria-live="polite" tabindex="-1">{actionMessage}</p>
    {/if}

    {#if status && canStageInitialProfile}
      <form class="settings-card runtime-initial-profile runtime-editor" onsubmit={stageInitialProfile} aria-labelledby="runtime-initial-profile-title">
        <span class="eyebrow">Start with CPU search</span>
        <h2 id="runtime-initial-profile-title">Connect image search</h2>
        <p class="settings-note">{status.managed_cpu ? 'Local CPU search is included in this installation. Carlina manages the connection for you.' : 'Add local search with the CPU model, or choose a cloud provider. Local AI can be included when installing Carlina.'}</p>
        <fieldset class="runtime-preset-choices" disabled={editingLocked || !canStageInitialProfile}>
          <legend>Choose a provider</legend>
          <label class="runtime-preset-choice" class:chosen={initialPreset === 'siglip2_cpu'}>
            <input type="radio" name="initial-runtime-preset" checked={initialPreset === 'siglip2_cpu'} onchange={() => chooseInitialPreset('siglip2_cpu')} />
            <span><strong>SigLIP2 on CPU <small>Recommended</small></strong><span>No GPU or commercial account needed. Uses the installed local CPU service.</span></span>
          </label>
          <details class="runtime-cloud-choice">
            <summary>Use Google Cloud instead</summary>
            <label class="runtime-preset-choice" class:chosen={initialPreset === 'vertex_gemini_embedding_2_global_768_raw'}>
              <input type="radio" name="initial-runtime-preset" checked={initialPreset === 'vertex_gemini_embedding_2_global_768_raw'} onchange={() => chooseInitialPreset('vertex_gemini_embedding_2_global_768_raw')} />
              <span><strong>Vertex Gemini Embedding 2</strong><span>Requires your Google Cloud service account. Processing uses Google's service and may incur charges.</span></span>
            </label>
          </details>
          {#if initialPreset === 'siglip2_cpu'}
            {#if useManagedCPU}
              <p class="settings-note">Connect to check and enable the local model. Your photos are processed on this server.</p>
            {:else if !status.managed_cpu}
              <p class="settings-note">The local service needs to be installed first. Allow about 1.8 GB for downloads, 3 GB of disk space plus free working space, and up to 4 GB of memory for the model service.</p>
            {/if}
            <details class="runtime-cloud-choice">
              <summary>Advanced: connect an existing local service</summary>
              {#if status.managed_cpu}
                <label>
                  <input type="checkbox" checked={manualCPUService} onchange={(event) => { manualCPUService = event.currentTarget.checked; initialCredential = ''; }} />
                  Use a separately managed CPU service
                </label>
              {/if}
              {#if !useManagedCPU}
                <label class="runtime-initial-credential">
                  CPU service key
                  <input name="initial-provider-credential" type="password" autocomplete="new-password" spellcheck="false" value={initialCredential} oninput={updateInitialCredential} aria-describedby="runtime-initial-credential-help" required />
                </label>
                <small id="runtime-initial-credential-help">Use the full key for your existing local service. It is stored securely and cleared from this form after submission.</small>
              {/if}
            </details>
          {:else}
            <label class="runtime-initial-credential">
              Google Cloud service-account JSON file
              <input type="file" accept=".json,application/json" onchange={(event) => void readVertexFile(event, false)} disabled={editingLocked} />
            </label>
            <details class="runtime-cloud-choice"><summary>Paste the JSON instead</summary>
            <label class="runtime-initial-credential">
              Google Cloud service-account credential JSON
              <input name="initial-provider-credential" type="password" autocomplete="new-password" spellcheck="false" value={initialCredential} oninput={updateInitialCredential} aria-describedby="runtime-initial-credential-help" required />
            </label>
            <small id="runtime-initial-credential-help">Paste the complete service-account JSON. It is stored securely and cleared from this form after submission.</small>
            </details>
          {/if}
        </fieldset>
        <p class="settings-note">Connecting checks the model and enables the provider. Library images are indexed only after you start a library build.</p>
        <button class="primary-action" type="submit" disabled={editingLocked || !canStageInitialProfile || (!useManagedCPU && Boolean(initialRuntimeCredentialIssue(initialPreset, initialCredential)))}>{actionPending === 'initial' ? 'Checking and connecting…' : !status.adapter_available ? 'Save provider profile' : useManagedCPU ? 'Enable local search' : initialPreset === 'siglip2_cpu' ? 'Connect CPU service' : 'Connect Google Cloud'}</button>
      </form>
    {:else if status?.active_revision_id}
      <article class="settings-card runtime-connection-card">
        <span class="eyebrow">Provider configured</span>
        <h2>Build search for your library</h2>
        <p>An active provider profile is configured. Each library keeps its own index; starting a replacement keeps its current search available until the new index is ready.</p>
        {#if onopenlibraries}<button class="primary-action" type="button" onclick={onopenlibraries}>Choose a library to index</button>{/if}
      </article>
    {:else if status && selectedRevision}
      <article class="settings-card runtime-connection-card">
        <span class="eyebrow">Profile saved</span>
        <h2>Finish connecting the provider</h2>
        <p>Check that the service is running with the matching key, then try the connection again. You can change the saved key in advanced settings below.</p>
        <button class="primary-action" type="button" onclick={() => void retryInitialConnection()} disabled={editingLocked || !status.adapter_available || !selectedRevision.adapter_available}>{actionPending === 'connect' ? 'Checking and connecting…' : 'Check connection and enable'}</button>
      </article>
    {/if}

    {#if canAddVertex}
      <form class="settings-card runtime-connection-card" onsubmit={addVertex} aria-labelledby="runtime-add-vertex-title">
        <span class="eyebrow">Optional cloud processing</span>
        <h2 id="runtime-add-vertex-title">Add Google Cloud</h2>
        <p>Use Vertex for Gemini image search and visual analysis. Your existing CPU provider stays in this setup. Connecting the account does not start processing your library.</p>
        <label>Service-account JSON file<input type="file" accept=".json,application/json" onchange={(event) => void readVertexFile(event, true)} disabled={editingLocked} /></label>
        <details><summary>Paste the JSON instead</summary><label>Service-account credential JSON<input type="password" autocomplete="new-password" spellcheck="false" bind:value={additionalVertexCredential} disabled={editingLocked} /></label></details>
        <button type="submit" class="primary-action" disabled={editingLocked || !additionalVertexCredential}>{actionPending === 'add-vertex' ? 'Checking and connecting…' : 'Add and connect Vertex'}</button>
      </form>
    {/if}

    {#if latestRevision}
      {#key `${auth.session.id}:${latestRevision.revision_id}`}
        <EmbeddingProfileSetup disabled={editingLocked || draftIsDirty} onstage={addEmbeddingProfile} />
      {/key}
      {#if draftIsDirty}<p class="settings-note">Stage or discard your current provider edits before adding a model.</p>{/if}
    {/if}

    <details class="runtime-advanced" bind:open={advancedExpanded}>
      <summary>Provider details and advanced settings</summary>
    <section class="runtime-status-grid" aria-label="Runtime status">
      <article class="settings-card runtime-status-card">
        <span class="eyebrow">Current runtime</span>
        <h2>Generation and health</h2>
        {#if loading && !status}
          <p class="settings-note" aria-live="polite">Loading safe runtime status…</p>
        {:else if status}
          {@const runtimeStatus = status}
          <dl>
            <div><dt>Activation generation</dt><dd>{runtimeStatus.activation_generation}</dd></div>
            <div><dt>Active revision</dt><dd>{runtimeStatus.active_revision_id ? `Revision ${runtimeStatus.revisions.find((item) => item.revision_id === runtimeStatus.active_revision_id)?.creation_sequence ?? 'not in recent list'}` : 'None active'}</dd></div>
            <div><dt>Latest revision</dt><dd>{runtimeStatus.latest_revision_id ? `Revision ${runtimeStatus.revisions.find((item) => item.revision_id === runtimeStatus.latest_revision_id)?.creation_sequence ?? 'not in recent list'}` : 'None staged'}</dd></div>
            <div><dt>Current-build validation</dt><dd>{runtimeStatus.adapter_available ? 'Trusted compatible binary available' : 'Trusted compatible binary unavailable'}</dd></div>
          </dl>
          {#if !runtimeStatus.adapter_available}
            <p class="runtime-warning" aria-describedby="runtime-build-recovery">{trustedBinaryMessage}</p>
            <p id="runtime-build-recovery" class="settings-note">Use the protected galleryd settings CLI to inspect or recover settings while a compatible binary is unavailable.</p>
          {/if}
        {/if}
      </article>

      <article class="settings-card runtime-recent-card">
        <span class="eyebrow">Revision timeline</span>
        <h2>Recent revisions</h2>
        {#if status?.revisions.length}
          <ol class="runtime-revision-list">
            {#each status.revisions as revision (revision.revision_id)}
              <li>
                <button
                  class:active={selectedRevision?.revision_id === revision.revision_id}
                  type="button"
                  onclick={() => void selectRevision(revision.revision_id)}
                  disabled={editingLocked}
                  aria-current={selectedRevision?.revision_id === revision.revision_id ? 'true' : undefined}
                >
                  <span><strong>Revision {revision.creation_sequence}</strong><small>{formatDate(revision.created_at)}</small></span>
                  <span class="runtime-revision-state">{revision.active ? 'Active' : revision.latest ? 'Latest' : 'Recent'} · {validationLabel(revision.validation)}</span>
                </button>
              </li>
            {/each}
          </ol>
          <p class="settings-note">Recent revisions only — this is not a complete history.</p>
        {:else if status}
          <p class="settings-note">No provider profile has been saved yet.</p>
        {/if}
      </article>
    </section>

    {#if conflictDraft}
      <section id="runtime-conflict" class="runtime-conflict" aria-labelledby="runtime-conflict-title" role="alert" tabindex="-1">
        <div>
          <span class="eyebrow">Concurrent change</span>
          <h2 id="runtime-conflict-title">Your safe draft is preserved</h2>
          <p>Reload the current server version, then reapply only the editable fields. Replacement credential values are intentionally not retained.</p>
          {#if !conflictServerReloaded}
            <p class="runtime-draft-warning">Reload the server version successfully before reapplying this draft.</p>
          {/if}
        </div>
        <div class="runtime-inline-actions">
          <button class="secondary-action" type="button" onclick={() => void reloadServerVersion()} disabled={editingLocked}>Reload server version</button>
          <button class="primary-action" type="button" onclick={() => void reapplyMyEdits()} disabled={!canReapplyConflictDraft(conflictServerReloaded, latestRevision, conflictDraft) || editingLocked}>Reapply my edits</button>
        </div>
      </section>
    {/if}

    {#if latestRevision && draft}
      <form class="settings-card runtime-editor" onsubmit={stage} aria-labelledby="runtime-editor-title">
        <span class="eyebrow">Successor draft</span>
        <h2 id="runtime-editor-title" tabindex="-1">Edit the latest revision</h2>
        <p class="settings-note">Only provider name, eligible HTTP endpoint, timeout, image limit and write-only credential action can change. Provider key, kind, location and space/model identity are immutable here.</p>
        <fieldset disabled={editingLocked}>
          <legend>Safe provider changes</legend>
          {#each latestRevision.providers as provider, index (provider.key)}
            {@const providerDraft = selectedProviderDraft(provider)}
            {#if providerDraft}
              {@const endpointWarning = endpointChangeNeedsCredentialAction(provider, providerDraft)}
              {@const actionOptions = credentialActionOptions(provider)}
              <fieldset class="runtime-provider-editor">
                <legend>{provider.display_name} <span>({providerKindLabel(provider.kind)} · {provider.key})</span></legend>
                <div class="runtime-edit-grid">
                  <label>
                    Display name
                    <input name={`display-name-${index}`} value={providerDraft.display_name} oninput={(event) => updateText(provider.key, 'display_name', event)} required />
                  </label>
                  <label>
                    HTTP endpoint
                    <input
                      name={`endpoint-${index}`}
                      type="url"
                      value={providerDraft.endpoint}
                      oninput={(event) => updateText(provider.key, 'endpoint', event)}
                      disabled={!endpointIsEditable(provider.kind)}
                      aria-describedby={`endpoint-help-${index}${endpointWarning ? ` endpoint-warning-${index}` : ''}`}
                    />
                    <small id={`endpoint-help-${index}`}>{endpointIsEditable(provider.kind) ? 'Only this saved HTTP endpoint is editable; redirects remain server-controlled.' : 'Vertex endpoint is fixed by the provider location.'}</small>
                    {#if endpointWarning}
                      <small id={`endpoint-warning-${index}`} class="runtime-warning">This provider has a set credential. Changing its endpoint requires Rotate or Clear; unchanged credentials cannot be relayed.</small>
                    {/if}
                  </label>
                  <label>
                    Request timeout
                    <input name={`timeout-${index}`} value={providerDraft.request_timeout} oninput={(event) => updateText(provider.key, 'request_timeout', event)} required aria-describedby={`timeout-help-${index}`} />
                    <small id={`timeout-help-${index}`}>Use the existing duration form, such as 10s or 1m.</small>
                  </label>
                  <label>
                    Maximum image bytes
                    <input name={`max-image-bytes-${index}`} type="number" min="1" step="1" value={providerDraft.max_image_bytes} oninput={(event) => updateNumber(provider.key, event)} required aria-describedby={`bytes-help-${index}`} />
                    <small id={`bytes-help-${index}`}>Current limit: {formatBytes(provider.max_image_bytes)}.</small>
                  </label>
                </div>
                <div class="runtime-provider-readout" aria-label={`${provider.display_name} safe identity`}>
                  <span>Credential: <strong>{provider.credential_state === 'set' ? 'Set' : 'Unset'}</strong>{provider.credential_fingerprint ? ` · fingerprint ${provider.credential_fingerprint}` : ''}{provider.credential_created_at ? ` · recorded ${formatDate(provider.credential_created_at)}` : ''}</span>
                  {#if provider.location}<span>Location: <strong>{provider.location}</strong></span>{/if}
                </div>
                <fieldset class="runtime-credential-fieldset">
                  <legend>Credential action</legend>
                  <label>
                    Action
                    <select name={`credential-action-${index}`} value={providerDraft.credential_action} onchange={(event) => updateCredentialAction(provider.key, (event.currentTarget as HTMLSelectElement).value as RuntimeCredentialAction)} aria-describedby={`credential-help-${index}${endpointWarning ? ` endpoint-warning-${index}` : ''}`}>
                      {#each actionOptions as option (option.value)}
                        <option value={option.value}>{option.label}</option>
                      {/each}
                    </select>
                  </label>
                  <small id={`credential-help-${index}`}>{credentialActionExplanation(provider)} Credential values are write-only. They are never shown after a submitted request.</small>
                  {#if providerDraft.credential_action === 'set' || providerDraft.credential_action === 'rotate'}
                    <label>
                      {providerDraft.credential_action === 'rotate' ? 'Replacement credential' : 'Credential'}
                      <input name={`credential-${index}`} type="password" autocomplete="new-password" value={credentialValues[provider.key] ?? ''} oninput={(event) => updateCredentialValue(provider.key, event)} aria-describedby={`credential-help-${index}`} required />
                    </label>
                  {/if}
                  {#if providerDraft.credential_action === 'rotate' || providerDraft.credential_action === 'clear'}
                    <label class="runtime-confirmation">
                      <input type="checkbox" checked={hasConfirmedCredentialAction(providerDraft)} onchange={(event) => updateCredentialConfirmation(provider.key, event)} />
                      <span>I confirm this will {providerDraft.credential_action === 'rotate' ? 'replace the stored credential' : 'remove the stored credential'} for this successor revision.</span>
                    </label>
                  {/if}
                </fieldset>
              </fieldset>
            {/if}
          {/each}
        </fieldset>
        {#if stageIssue}
          <p class="runtime-draft-warning" aria-live="polite">{stageIssue}</p>
        {/if}
        <div class="runtime-inline-actions">
          <button class="primary-action" type="submit" disabled={editingLocked || Boolean(stageIssue)}>{actionPending === 'stage' ? 'Staging…' : 'Stage successor revision'}</button>
          <button class="secondary-action" type="button" disabled={editingLocked || !draftIsDirty} onclick={() => resetDraft(latestRevision)}>Discard local edits</button>
        </div>
      </form>
    {/if}

    {#if selectedRevision}
      <article class="settings-card runtime-revision-detail" aria-labelledby="runtime-revision-title">
        <span class="eyebrow">Selected immutable revision</span>
        <h2 id="runtime-revision-title" tabindex="-1">Revision {selectedRevision.creation_sequence}</h2>
        <dl class="runtime-detail-list">
          <div><dt>Created</dt><dd>{formatDate(selectedRevision.created_at)}</dd></div>
          <div><dt>State</dt><dd>{selectedIsActive ? 'Active' : selectedRevision.revision_id === status?.latest_revision_id ? 'Latest staged revision' : 'Recent revision'}</dd></div>
          <div><dt>Current-build validation</dt><dd>{validationLabel(selectedRevision.validation)}{selectedRevision.validation.code ? ` · ${selectedRevision.validation.code}` : ''}</dd></div>
        </dl>

        <section class="runtime-provider-details" aria-label={`Safe provider identities for revision ${selectedRevision.creation_sequence}`}>
          {#each selectedRevision.providers as provider (provider.key)}
            <article>
              <header><strong>{provider.display_name}</strong><span>{providerKindLabel(provider.kind)} · {provider.key}</span></header>
              <dl>
                {#if provider.endpoint}<div><dt>Endpoint</dt><dd>{provider.endpoint}</dd></div>{/if}
                {#if provider.location}<div><dt>Location</dt><dd>{provider.location}</dd></div>{/if}
                <div><dt>Timeout / limit</dt><dd>{provider.request_timeout} / {formatBytes(provider.max_image_bytes)}</dd></div>
                <div><dt>Credential</dt><dd>{provider.credential_state === 'set' ? 'Set' : 'Unset'}{provider.credential_fingerprint ? ` · ${provider.credential_fingerprint}` : ''}{provider.credential_created_at ? ` · ${formatDate(provider.credential_created_at)}` : ''}</dd></div>
              </dl>
              <ul class="runtime-space-list" aria-label={`${provider.display_name} immutable spaces`}>
                {#each provider.spaces as space (`${space.key}-${space.version}`)}
                  <li><strong>{space.display_name}</strong><span>{space.key} v{space.version} · {space.model_id} ({space.model_revision}) · {space.dimension} dimensions · {space.input_recipe_key}/{space.input_format_key}</span></li>
                {/each}
              </ul>
            </article>
          {/each}
        </section>

        <div class="runtime-inline-actions">
          <button class="secondary-action" type="button" onclick={() => void validateSelectedRevision()} disabled={editingLocked || !selectedRevision.adapter_available || !status?.adapter_available}>{actionPending === 'validate' ? 'Validating…' : 'Validate current build'}</button>
          <button class="primary-action" type="button" onclick={requestActivation} disabled={editingLocked || !selectedCanActivate || selectedIsActive}>{selectedRevision.revision_id === status?.latest_revision_id ? 'Activate revision' : 'Roll back by activating this revision'}</button>
        </div>
        {#if selectedRevision.validation.status !== 'ok'}
          <p class="runtime-draft-warning">Activation is disabled until this exact revision has a successful validation for the current trusted build.</p>
        {/if}
        {#if activationConfirmation}
          <fieldset class="runtime-activation-confirmation">
            <legend>{activationConfirmation === 'rollback' ? 'Confirm rollback activation' : 'Confirm activation'}</legend>
            <p>{activationConfirmation === 'rollback' ? 'This activates the older validated revision as a rollback.' : 'This activates the selected validated revision.'} Every activation, including rollback, creates a new generation.</p>
            <div class="runtime-inline-actions">
              <button class="primary-action" type="button" onclick={() => void confirmActivation()} disabled={editingLocked}>{actionPending === 'activate' ? 'Activating…' : activationConfirmation === 'rollback' ? 'Confirm rollback activation' : 'Confirm activation'}</button>
              <button class="secondary-action" type="button" onclick={() => (activationConfirmation = '')} disabled={editingLocked}>Cancel</button>
            </div>
          </fieldset>
        {/if}
      </article>
    {/if}
    </details>
    <VisualAnalysisView {auth} refreshKey={analysisRefreshKey} />
  </section>
{/if}

<style>
  .runtime-initial-profile, .runtime-connection-card { display: grid; gap: 22px; max-width: 860px; padding: clamp(24px, 4vw, 40px); box-shadow: none; background: var(--paper-raised); }
  .runtime-initial-profile h2, .runtime-connection-card h2 { margin: 0; font-family: Georgia, 'Times New Roman', serif; font-size: clamp(27px, 4vw, 34px); font-weight: 400; line-height: 1.25; }
  .runtime-initial-profile p, .runtime-connection-card p { margin: 0; max-width: 70ch; color: var(--ink-soft); font-size: 14px; line-height: 1.8; }
  .runtime-preset-choices { display: grid; grid-template-columns: minmax(0, 1fr); gap: 22px; min-width: 0; margin: 0; padding: 0; border: 0; }
  .runtime-preset-choices legend { margin-bottom: 16px; font-size: 13px; font-weight: 600; }
  .runtime-preset-choice { display: grid; grid-template-columns: 20px minmax(0, 1fr); align-items: start; gap: 14px; padding: 20px; border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
  .runtime-preset-choice.chosen { border-color: color-mix(in srgb, var(--purple) 45%, var(--line)); background: color-mix(in srgb, var(--purple-soft) 12%, transparent); }
  .runtime-preset-choice input { width: 18px; height: 18px; min-height: 18px; margin: 3px 0 0; padding: 0; accent-color: var(--purple); }
  .runtime-preset-choice > span { display: grid; gap: 9px; }
  .runtime-preset-choice strong { color: var(--ink); font-size: 15px; font-weight: 600; }
  .runtime-preset-choice strong small { margin-left: 12px; color: var(--purple); font-size: 11px; font-weight: 600; }
  .runtime-preset-choice span span { color: var(--ink-soft); font-size: 14px; line-height: 1.7; }
  .runtime-cloud-choice { border-bottom: 1px solid var(--line); padding-bottom: 16px; }
  .runtime-cloud-choice summary, .runtime-advanced > summary { min-height: 44px; box-sizing: border-box; padding: 10px 0; color: var(--ink); cursor: pointer; font-size: 14px; font-weight: 600; line-height: 1.6; }
  .runtime-cloud-choice .runtime-preset-choice { margin-top: 18px; }
  .runtime-initial-credential { display: grid; gap: 12px; color: var(--ink); font-size: 13px; font-weight: 600; }
  .runtime-initial-credential input { box-sizing: border-box; min-width: 0; min-height: 46px; padding: 11px 14px; border: 1px solid var(--line-strong); border-radius: 6px; background: var(--paper); color: var(--ink); font-size: 15px; }
  .runtime-initial-profile > button, .runtime-connection-card > button { justify-self: start; min-height: 46px; padding: 12px 24px; }
  .runtime-advanced { margin-top: 28px; padding-top: 20px; border-top: 1px solid var(--line); }
  .runtime-advanced > summary { margin-bottom: 22px; }
  summary:focus-visible, input:focus-visible { outline: 2px solid var(--purple); outline-offset: 3px; }
  @media (max-width: 600px) {
    .runtime-initial-profile, .runtime-connection-card { padding: 24px 18px; }
    .runtime-preset-choice { padding: 18px 14px; }
    .runtime-preset-choice strong small { display: block; margin: 6px 0 0; }
    .runtime-initial-profile > button, .runtime-connection-card > button { justify-self: stretch; }
  }
</style>
