<script lang="ts">
  import { onDestroy, onMount, tick } from 'svelte';
  import { APIError, type AuthenticatedSession } from './auth';
  import {
    activateMapProfile,
    canViewMapProfileSettings,
    getMapProfileSettings,
    mapProfileStageIssue,
    isIndeterminateMapProfileTransportError,
    newMapProfileIdempotencyKey,
    mapProfileStageRequest,
    stageMapProfile,
    validateMapProfile,
    type MapProfileActivationInput,
    type MapProfileCandidate,
    type MapProfileOpenVector,
    type MapProfileSettings,
    type MapProfileStageInput
  } from './map-profile-settings';

  let {
    auth,
    mapProfileSettingsEnabled
  }: { auth: AuthenticatedSession; mapProfileSettingsEnabled: boolean } = $props();

  let settings = $state<MapProfileSettings | null>(null);
  let loading = $state(false);
  let actionPending = $state('');
  let errorMessage = $state('');
  let statusMessage = $state('');
  let profile = $state<'disabled' | 'open-vector'>('disabled');
  let stylePath = $state('/maps/open/style.json');
  let attribution = $state('');
  let attributionURL = $state('');
  let centerLongitude = $state(0);
  let centerLatitude = $state(0);
  let initialZoom = $state(3);
  let boundsEnabled = $state(false);
  let boundsWest = $state(-180);
  let boundsSouth = $state(-85.05112878);
  let boundsEast = $state(180);
  let boundsNorth = $state(85.05112878);
  let minZoom = $state<number | undefined>(undefined);
  let maxZoom = $state<number | undefined>(undefined);
  let activationCandidateID = $state('');
  let pageHeading = $state<HTMLElement>();
  let previousActionOrigin: HTMLElement | null = null;
  let statusController: AbortController | null = null;
  let actionController: AbortController | null = null;
  let identityScope = '';
  let actionEpoch = 0;
  let refreshEpoch = 0;
  let reconciliationRequired = $state(false);
  type RetryDescriptor =
    | { operation: 'stage'; payload: { input: MapProfileStageInput }; idempotencyKey: string }
    | { operation: 'validate'; payload: { documentID: string }; idempotencyKey: string }
    | { operation: 'activate'; payload: { documentID: string; input: MapProfileActivationInput }; idempotencyKey: string };
  let retryDescriptor = $state<RetryDescriptor | null>(null);

  type OwnerGuard = () => boolean;
  type ActionOwner = {
    controller: AbortController;
    isCurrent: OwnerGuard;
  };

  const isAdministrator = $derived(
    canViewMapProfileSettings(auth.user.system_role, mapProfileSettingsEnabled)
  );
  const commandLocked = $derived(Boolean(loading || actionPending || reconciliationRequired));
  const stageInput = $derived.by<MapProfileStageInput>(() => {
    if (profile === 'disabled') return { profile: 'disabled' };
    const openVector: MapProfileOpenVector = {
      style_path: stylePath,
      attribution,
      ...(attributionURL ? { attribution_url: attributionURL } : {}),
      center: [centerLongitude, centerLatitude],
      initial_zoom: initialZoom,
      ...(boundsEnabled ? { bounds: [boundsWest, boundsSouth, boundsEast, boundsNorth] } : {}),
      ...(minZoom !== undefined ? { min_zoom: minZoom } : {}),
      ...(maxZoom !== undefined ? { max_zoom: maxZoom } : {})
    };
    return { profile: 'open-vector', open_vector: openVector };
  });
  const stageIssue = $derived(mapProfileStageIssue(stageInput));
  const activationCandidate = $derived(
    settings?.candidates.find((candidate) => candidate.document_id === activationCandidateID) ?? null
  );
  const activationAllowed = $derived(
    Boolean(
      settings?.status.state === 'active' &&
        settings.status.activation_generation >= 1 &&
        activationCandidate?.activation_allowed &&
        activationCandidate.validation_id >= 1
    )
  );

  $effect(() => {
    const nextIdentityScope = `${auth.session.id}\u0000${auth.user.id}`;
    if (!identityScope) {
      identityScope = nextIdentityScope;
    } else if (nextIdentityScope !== identityScope) {
      identityScope = nextIdentityScope;
      resetForIdentityChange();
      if (isAdministrator) void refresh(true);
      return;
    }
    if (!isAdministrator) resetForIdentityChange();
  });

  onMount(() => {
    if (isAdministrator) void refresh(true);
  });

  onDestroy(() => {
    actionEpoch += 1;
    refreshEpoch += 1;
    statusController?.abort();
    actionController?.abort();
  });

  async function refresh(focusHeading = false, owner?: OwnerGuard): Promise<MapProfileSettings | null> {
    if (!isAdministrator || loading || (owner && !owner())) return null;
    const controller = new AbortController();
    const epoch = ++refreshEpoch;
    statusController?.abort();
    statusController = controller;
    loading = true;
    errorMessage = '';
    statusMessage = '';
    const ownsRefresh = () => refreshEpoch === epoch && statusController === controller && !controller.signal.aborted && (!owner || owner());
    try {
      const nextSettings = await getMapProfileSettings(fetch, controller.signal);
      if (!ownsRefresh()) return null;
      settings = nextSettings;
      reconciliationRequired = false;
      retryDescriptor = null;
      if (focusHeading) {
        await focusElement(pageHeading, ownsRefresh);
        if (!ownsRefresh()) return null;
      }
      return nextSettings;
    } catch (error) {
      if (!ownsRefresh()) return null;
      reconciliationRequired = true;
      if (controller.signal.aborted) return null;
      errorMessage = messageFor(error, 'Map profile settings could not be loaded.');
      await focusID('map-profile-error', ownsRefresh);
      return null;
    } finally {
      if (statusController === controller && refreshEpoch === epoch) {
        statusController = null;
        loading = false;
      }
    }
  }

  async function stage(event: SubmitEvent) {
    event.preventDefault();
    if (!settings || commandLocked || stageIssue) {
      if (stageIssue) {
        errorMessage = stageIssue;
        const scope = identityScope;
        await focusID('map-profile-error', () => identityScope === scope);
      }
      return;
    }
    previousActionOrigin = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    await runStage(mapProfileStageRequest(stageInput), newMapProfileIdempotencyKey());
  }

  async function validateCandidate(candidate: MapProfileCandidate) {
    if (commandLocked || candidate.validation_state === 'succeeded') return;
    previousActionOrigin = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    await runValidate(candidate.document_id, newMapProfileIdempotencyKey());
  }

  async function beginActivation(candidate: MapProfileCandidate) {
    if (commandLocked || !canActivate(candidate)) return;
    previousActionOrigin = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    activationCandidateID = candidate.document_id;
    const scope = identityScope;
    await focusID(`map-profile-activate-confirm-${candidate.document_id}`, () => identityScope === scope && activationCandidateID === candidate.document_id);
  }

  async function cancelActivation() {
    const scope = identityScope;
    activationCandidateID = '';
    await restoreActionFocus(() => identityScope === scope && activationCandidateID === '');
  }

  async function confirmActivation() {
    const candidate = activationCandidate;
    const activeStatus = settings?.status;
    if (
      commandLocked ||
      !candidate ||
      !activeStatus ||
      activeStatus.state !== 'active' ||
      !canActivate(candidate)
    ) return;
    await runActivate(candidate.document_id, {
      expected_activation_generation: activeStatus.activation_generation,
      validation_id: candidate.validation_id
    }, newMapProfileIdempotencyKey());
  }

  async function retryPending() {
    const descriptor = retryDescriptor;
    if (!descriptor || loading || actionPending) return;
    if (descriptor.operation === 'stage' && 'input' in descriptor.payload) {
      previousActionOrigin = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      await runStage(descriptor.payload.input, descriptor.idempotencyKey);
    } else if (descriptor.operation === 'validate' && 'documentID' in descriptor.payload && !('input' in descriptor.payload)) {
      previousActionOrigin = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      await runValidate(descriptor.payload.documentID, descriptor.idempotencyKey);
    } else if (descriptor.operation === 'activate' && 'documentID' in descriptor.payload && 'input' in descriptor.payload) {
      previousActionOrigin = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      await runActivate(descriptor.payload.documentID, descriptor.payload.input, descriptor.idempotencyKey);
    }
  }

  async function runStage(input: MapProfileStageInput, idempotencyKey: string) {
    const owner = beginAction('stage');
    const descriptor: RetryDescriptor = { operation: 'stage', payload: { input: mapProfileStageRequest(input) }, idempotencyKey };
    retryDescriptor = null;
    reconciliationRequired = true;
    errorMessage = '';
    statusMessage = '';
    try {
      const staged = await stageMapProfile(input, auth.csrf_token, { signal: owner.controller.signal, idempotencyKey });
      if (!owner.isCurrent()) return;
      const fresh = await refresh(false, owner.isCurrent);
      if (!owner.isCurrent()) return;
      if (!fresh) {
        errorMessage = 'The profile was staged, but its refreshed status is unavailable. Use Refresh before another action.';
        await focusID('map-profile-error', owner.isCurrent);
        return;
      }
      if (fresh.status.state === 'active' && fresh.status.document_id === staged.document_id) {
        statusMessage = 'This identical map profile is already active.';
      } else {
        statusMessage = `${input.profile === 'disabled' ? 'Disabled map profile' : 'Open-vector map profile'} is staged. Validate it before activating it.`;
      }
      resetForm();
      await restoreActionFocus(owner.isCurrent);
    } catch (error) {
      if (!owner.isCurrent()) return;
      if (isIndeterminateMapProfileTransportError(error)) {
        retryDescriptor = descriptor;
        reconciliationRequired = true;
        errorMessage = 'The staging request outcome is unknown. Retry this same command or use Refresh before starting another action.';
        await focusID('map-profile-error', owner.isCurrent);
      } else {
        retryDescriptor = null;
        await handleMutationError(error, 'The map profile could not be staged.', owner);
      }
    } finally {
      finishAction(owner);
    }
  }

  async function runValidate(documentID: string, idempotencyKey: string) {
    const owner = beginAction(`validate-${documentID}`);
    const descriptor: RetryDescriptor = { operation: 'validate', payload: { documentID }, idempotencyKey };
    retryDescriptor = null;
    reconciliationRequired = true;
    errorMessage = '';
    statusMessage = '';
    try {
      const result = await validateMapProfile(documentID, auth.csrf_token, { signal: owner.controller.signal, idempotencyKey });
      if (!owner.isCurrent()) return;
      const fresh = await refresh(false, owner.isCurrent);
      if (!owner.isCurrent()) return;
      if (!fresh) {
        errorMessage = 'Validation completed, but its refreshed status is unavailable. Use Refresh before another action.';
        await focusID('map-profile-error', owner.isCurrent);
        return;
      }
      statusMessage = result.state === 'succeeded'
        ? 'The map profile is validated and ready for explicit activation.'
        : 'Validation failed; the candidate remains staged and can be validated again.';
      await restoreActionFocus(owner.isCurrent);
    } catch (error) {
      if (!owner.isCurrent()) return;
      if (isIndeterminateMapProfileTransportError(error)) {
        retryDescriptor = descriptor;
        reconciliationRequired = true;
        errorMessage = 'The validation request outcome is unknown. Retry this same command or use Refresh before starting another action.';
        await focusID('map-profile-error', owner.isCurrent);
      } else if (error instanceof APIError && error.status === 422) {
        retryDescriptor = null;
        const fresh = await refresh(false, owner.isCurrent);
        if (!owner.isCurrent()) return;
        errorMessage = 'Validation failed; the candidate remains staged and can be validated again.';
        if (!fresh) errorMessage += ' Use Refresh before another action.';
        await focusID('map-profile-error', owner.isCurrent);
      } else {
        retryDescriptor = null;
        await handleMutationError(error, 'The map profile could not be validated.', owner);
      }
    } finally {
      finishAction(owner);
    }
  }

  async function runActivate(documentID: string, input: MapProfileActivationInput, idempotencyKey: string) {
    const owner = beginAction(`activate-${documentID}`);
    const descriptor: RetryDescriptor = { operation: 'activate', payload: { documentID, input }, idempotencyKey };
    retryDescriptor = null;
    reconciliationRequired = true;
    errorMessage = '';
    statusMessage = '';
    try {
      const result = await activateMapProfile(documentID, input, auth.csrf_token, { signal: owner.controller.signal, idempotencyKey });
      if (!owner.isCurrent()) return;
      const fresh = await refresh(false, owner.isCurrent);
      if (!owner.isCurrent()) return;
      if (!fresh) {
        errorMessage = `Activation created generation ${result.activation_generation}, but its refreshed status is unavailable. Use Refresh before another action.`;
        await focusID('map-profile-error', owner.isCurrent);
        return;
      }
      activationCandidateID = '';
      statusMessage = `The map profile is active at generation ${result.activation_generation}.`;
      await restoreActionFocus(owner.isCurrent);
    } catch (error) {
      if (!owner.isCurrent()) return;
      if (isIndeterminateMapProfileTransportError(error)) {
        retryDescriptor = descriptor;
        reconciliationRequired = true;
        errorMessage = 'The activation request outcome is unknown. Retry this same command or use Refresh before starting another action.';
        await focusID('map-profile-error', owner.isCurrent);
      } else {
        retryDescriptor = null;
        await handleMutationError(error, 'The map profile could not be activated.', owner);
      }
    } finally {
      finishAction(owner);
    }
  }

  function canActivate(candidate: MapProfileCandidate): boolean {
    return Boolean(
      settings?.status.state === 'active' &&
        settings.status.activation_generation >= 1 &&
        candidate.activation_allowed &&
        candidate.validation_id >= 1
    );
  }

  function beginAction(label: string): ActionOwner {
    const controller = new AbortController();
    const epoch = ++actionEpoch;
    const scope = identityScope;
    actionController = controller;
    actionPending = label;
    return {
      controller,
      isCurrent: () => actionEpoch === epoch && actionController === controller && identityScope === scope && !controller.signal.aborted
    };
  }

  function finishAction(owner: ActionOwner) {
    if (!owner.isCurrent()) return;
    actionController = null;
    actionPending = '';
  }

  async function handleMutationError(error: unknown, fallback: string, owner: ActionOwner) {
    if (!owner.isCurrent()) return;
    errorMessage = messageFor(error, fallback);
    if (error instanceof APIError && error.status === 409) {
      const conflictMessage = errorMessage;
      statusMessage = 'The map profile state changed. Refreshing; refresh again before another action if needed.';
      const fresh = await refresh(false, owner.isCurrent);
      if (!owner.isCurrent()) return;
      errorMessage = conflictMessage;
      if (!fresh) errorMessage += ' Use Refresh before another action.';
    }
    await focusID('map-profile-error', owner.isCurrent);
  }

  function resetForIdentityChange() {
    actionEpoch += 1;
    refreshEpoch += 1;
    statusController?.abort();
    actionController?.abort();
    statusController = null;
    actionController = null;
    loading = false;
    actionPending = '';
    settings = null;
    reconciliationRequired = false;
    retryDescriptor = null;
    activationCandidateID = '';
    previousActionOrigin = null;
    errorMessage = '';
    statusMessage = '';
    resetForm();
  }

  function resetForm() {
    profile = 'disabled';
    stylePath = '/maps/open/style.json';
    attribution = '';
    attributionURL = '';
    centerLongitude = 0;
    centerLatitude = 0;
    initialZoom = 3;
    boundsEnabled = false;
    boundsWest = -180;
    boundsSouth = -85.05112878;
    boundsEast = 180;
    boundsNorth = 85.05112878;
    minZoom = undefined;
    maxZoom = undefined;
  }

  async function restoreActionFocus(guard?: OwnerGuard) {
    await tick();
    if (guard && !guard()) return;
    if (previousActionOrigin?.isConnected) {
      previousActionOrigin.focus();
    } else {
      await focusElement(pageHeading, guard);
      if (guard && !guard()) return;
    }
    if (!guard || guard()) previousActionOrigin = null;
  }

  async function focusID(id: string, guard?: OwnerGuard) {
    await tick();
    if (guard && !guard()) return;
    document.getElementById(id)?.focus();
  }

  async function focusElement(element: HTMLElement | undefined, guard?: OwnerGuard) {
    await tick();
    if (guard && !guard()) return;
    element?.focus();
  }

  function messageFor(error: unknown, fallback: string): string {
    if (!(error instanceof APIError)) return fallback;
    if (error.status === 401) return 'Your administrator session has expired. Sign in again.';
    if (error.status === 403) return 'This administrator action is no longer permitted.';
    if (error.status === 409) return 'The map profile state changed. Refresh before another action.';
    if (error.status === 422) return 'Validation failed; the candidate remains staged and can be validated again.';
    if (error.status === 503) return 'Map profile settings are temporarily unavailable. Try again shortly.';
    return fallback;
  }

  function validationLabel(candidate: MapProfileCandidate): string {
    if (candidate.validation_state === 'succeeded') return 'Validated and ready';
    if (candidate.validation_state === 'failed') return 'Validation failed';
    return 'Not validated';
  }

  function profileLabel(value: 'disabled' | 'open-vector'): string {
    return value === 'open-vector' ? 'Open vector' : 'Disabled';
  }
</script>

{#if !isAdministrator}
  <section class="map-profile-settings" aria-labelledby="map-profile-forbidden-title">
    <h1 id="map-profile-forbidden-title">Map profile settings</h1>
    <p class="form-message error" role="alert">Map profile settings are available only to administrators.</p>
  </section>
{:else}
  <section class="map-profile-settings" aria-labelledby="map-profile-title">
    <header class="settings-heading map-profile-heading">
      <div>
        <h1 id="map-profile-title" bind:this={pageHeading} tabindex="-1">Map profile settings</h1>
        <p>Stage a strict same-origin map profile, validate its bounded public resources, then activate it explicitly.</p>
      </div>
      <button class="secondary-action" type="button" onclick={() => void refresh()} disabled={loading || Boolean(actionPending)}>
        {loading ? 'Refreshing…' : 'Refresh'}
      </button>
    </header>

    {#if errorMessage}
      <p id="map-profile-error" class="form-message error" role="alert" tabindex="-1">{errorMessage}</p>
    {/if}
    {#if statusMessage}
      <p id="map-profile-status" class="form-message success" role="status" aria-live="polite" tabindex="-1">{statusMessage}</p>
    {/if}
    {#if reconciliationRequired}
      <p id="map-profile-stale" class="form-message error" role="alert">The displayed map profile status is stale. Refresh successfully before validating, activating, or staging another profile.</p>
    {/if}
    {#if retryDescriptor}
      <div class="map-profile-retry" role="group" aria-label="Retry uncertain map profile action">
        <p class="settings-note">The last request did not receive a definite response. Retry it with the same idempotency key, or use Refresh to reconcile first.</p>
        <button class="secondary-action" type="button" onclick={() => void retryPending()} disabled={loading || Boolean(actionPending)}>Retry last action</button>
      </div>
    {/if}

    <section class="settings-card map-profile-card" aria-labelledby="map-profile-current-title">
      <h2 id="map-profile-current-title">Current authority</h2>
      {#if loading && !settings}
        <p class="settings-note" role="status">Loading map profile settings…</p>
      {:else if settings?.status.state === 'active'}
        <dl class="map-profile-summary">
          <div><dt>Profile</dt><dd>{profileLabel(settings.status.profile)}</dd></div>
          <div><dt>Activation generation</dt><dd>{settings.status.activation_generation}</dd></div>
          <div><dt>Validation</dt><dd>{settings.status.validation_state === 'genesis' ? 'Genesis installation' : 'Validated'}</dd></div>
        </dl>
        {#if settings.status.profile === 'open-vector'}
          <p class="settings-note">The active open-vector configuration is intentionally not returned here. Stage a successor explicitly; this page never prefills or claims hidden active configuration.</p>
        {:else}
          <p class="settings-note">Maps are disabled. Places will not load map styles or provider resources until an open-vector successor is validated and activated.</p>
        {/if}
      {:else if settings}
        <p class="settings-note">No map profile is active. Stage and validate a supported successor before activation.</p>
      {/if}
    </section>

    <section class="settings-card map-profile-card" aria-labelledby="map-profile-candidates-title">
      <h2 id="map-profile-candidates-title">Staged candidates</h2>
      {#if settings?.candidates.length}
        <ul class="map-profile-candidates">
          {#each settings.candidates as candidate (candidate.document_id)}
            <li class="map-profile-candidate">
              <div class="map-profile-candidate-summary">
                <strong>{profileLabel(candidate.profile)}</strong>
                <span>{validationLabel(candidate)}</span>
                {#if candidate.profile === 'disabled'}
                  <small>Disabled profile: map resources remain off.</small>
                {:else if candidate.open_vector}
                  <small>Style path: <code>{candidate.open_vector.style_path}</code></small>
                  <small>Attribution: {candidate.open_vector.attribution}</small>
                {/if}
              </div>
              <div class="map-profile-actions">
                {#if candidate.validation_state !== 'succeeded'}
                  <button class="secondary-action" type="button" onclick={() => void validateCandidate(candidate)} disabled={commandLocked}>
                    {actionPending === `validate-${candidate.document_id}` ? 'Validating…' : 'Validate'}
                  </button>
                {:else if canActivate(candidate)}
                  {#if activationCandidateID === candidate.document_id}
                    <div class="map-profile-activation-confirm" role="group" aria-labelledby={`map-profile-activate-label-${candidate.document_id}`}>
                      <p id={`map-profile-activate-label-${candidate.document_id}`}>Activate this validated {profileLabel(candidate.profile).toLowerCase()} profile?</p>
                      <button id={`map-profile-activate-confirm-${candidate.document_id}`} class="primary-action" type="button" onclick={() => void confirmActivation()} disabled={commandLocked || !activationAllowed}>
                        {actionPending === `activate-${candidate.document_id}` ? 'Activating…' : 'Confirm activation'}
                      </button>
                      <button class="quiet-action" type="button" onclick={() => void cancelActivation()} disabled={commandLocked}>Cancel</button>
                    </div>
                  {:else}
                    <button class="primary-action" type="button" onclick={() => void beginActivation(candidate)} disabled={commandLocked}>Activate</button>
                  {/if}
                {:else}
                  <small class="map-profile-unavailable">Activation becomes available after a current active generation and successful validation.</small>
                {/if}
              </div>
            </li>
          {/each}
        </ul>
      {:else if settings}
        <p class="settings-note">No staged map profiles are waiting for validation.</p>
      {/if}
    </section>

    <section class="settings-card map-profile-card" aria-labelledby="map-profile-stage-title">
      <h2 id="map-profile-stage-title">Stage an immutable successor</h2>
      <p class="settings-note">Staging never edits the current authority. Validation and activation are separate deliberate actions.</p>
      <form class="map-profile-form" onsubmit={stage}>
        <fieldset disabled={commandLocked}>
          <legend>Profile</legend>
          <label class="map-profile-choice">
            <input type="radio" name="map-profile" value="disabled" bind:group={profile} />
            <span><strong>Disabled</strong><small>Keep map rendering and provider resources off.</small></span>
          </label>
          <label class="map-profile-choice">
            <input type="radio" name="map-profile" value="open-vector" bind:group={profile} />
            <span><strong>Open vector</strong><small>Use one validated same-origin style and public attribution.</small></span>
          </label>
        </fieldset>

        {#if profile === 'disabled'}
          <p class="map-profile-disabled-body">Maps are disabled. Places will remain unavailable until an open-vector successor is validated and activated.</p>
        {:else}
          <fieldset class="map-profile-open-vector" disabled={commandLocked}>
            <legend>Open-vector configuration</legend>
            <label for="map-profile-style-path">Style path <small>Same-origin absolute path, without query, fragment, or traversal.</small></label>
            <input id="map-profile-style-path" type="text" bind:value={stylePath} autocomplete="off" spellcheck="false" />
            <label for="map-profile-attribution">Attribution <small>Required, at most 256 characters.</small></label>
            <input id="map-profile-attribution" type="text" bind:value={attribution} maxlength="256" />
            <label for="map-profile-attribution-url">Attribution URL <small>Optional absolute HTTPS URL, at most 2048 characters.</small></label>
            <input id="map-profile-attribution-url" type="url" bind:value={attributionURL} maxlength="2048" autocomplete="url" spellcheck="false" />
            <div class="map-profile-number-grid">
              <label for="map-profile-center-longitude">Center longitude</label>
              <input id="map-profile-center-longitude" type="number" min="-180" max="180" step="any" bind:value={centerLongitude} />
              <label for="map-profile-center-latitude">Center latitude</label>
              <input id="map-profile-center-latitude" type="number" min="-85.05112878" max="85.05112878" step="any" bind:value={centerLatitude} />
              <label for="map-profile-initial-zoom">Initial zoom</label>
              <input id="map-profile-initial-zoom" type="number" min="0" max="22" step="any" bind:value={initialZoom} />
            </div>
            <label class="map-profile-check">
              <input type="checkbox" bind:checked={boundsEnabled} />
              <span>Limit the map to ordered bounds containing the center.</span>
            </label>
            {#if boundsEnabled}
              <div class="map-profile-number-grid">
                <label for="map-profile-bounds-west">Bounds west</label>
                <input id="map-profile-bounds-west" type="number" min="-180" max="180" step="any" bind:value={boundsWest} />
                <label for="map-profile-bounds-south">Bounds south</label>
                <input id="map-profile-bounds-south" type="number" min="-85.05112878" max="85.05112878" step="any" bind:value={boundsSouth} />
                <label for="map-profile-bounds-east">Bounds east</label>
                <input id="map-profile-bounds-east" type="number" min="-180" max="180" step="any" bind:value={boundsEast} />
                <label for="map-profile-bounds-north">Bounds north</label>
                <input id="map-profile-bounds-north" type="number" min="-85.05112878" max="85.05112878" step="any" bind:value={boundsNorth} />
              </div>
            {/if}
            <div class="map-profile-number-grid">
              <label for="map-profile-min-zoom">Minimum zoom <small>Optional</small></label>
              <input id="map-profile-min-zoom" type="number" min="0" max="22" step="any" bind:value={minZoom} />
              <label for="map-profile-max-zoom">Maximum zoom <small>Optional</small></label>
              <input id="map-profile-max-zoom" type="number" min="0" max="22" step="any" bind:value={maxZoom} />
            </div>
          </fieldset>
        {/if}
        <div class="map-profile-form-actions">
          <button class="primary-action" type="submit" disabled={commandLocked || Boolean(stageIssue)}>
            {actionPending === 'stage' ? 'Staging…' : 'Stage successor'}
          </button>
          {#if stageIssue}<small class="settings-note">{stageIssue}</small>{/if}
        </div>
      </form>
    </section>
  </section>
{/if}

<style>
  .map-profile-settings { display: grid; gap: 18px; min-width: 0; }
  .map-profile-heading { align-items: flex-start; }
  .map-profile-heading h1 { margin: 0; }
  .map-profile-heading p { max-width: 700px; margin: 6px 0 0; color: var(--ink-soft); font-size: 11px; line-height: 1.45; }
  .map-profile-card { display: grid; gap: 13px; }
  .map-profile-card h2 { margin: 0; font-size: 20px; }
  .map-profile-summary { display: grid; gap: 0; margin: 0; }
  .map-profile-summary > div { display: flex; justify-content: space-between; gap: 16px; padding: 10px 0; border-bottom: 1px solid var(--line); }
  .map-profile-summary dt { color: var(--ink-faint); font-size: 10px; }
  .map-profile-summary dd { margin: 0; font-size: 11px; font-weight: 650; text-align: right; }
  .map-profile-candidates { display: grid; gap: 9px; margin: 0; padding: 0; list-style: none; }
  .map-profile-candidate { display: flex; align-items: flex-start; justify-content: space-between; gap: 16px; padding: 13px 0; border-top: 1px solid var(--line); }
  .map-profile-candidate:first-child { padding-top: 0; border-top: 0; }
  .map-profile-candidate-summary { display: grid; min-width: 0; gap: 4px; }
  .map-profile-candidate-summary strong { font-size: 13px; }
  .map-profile-candidate-summary span, .map-profile-candidate-summary small, .map-profile-unavailable { color: var(--ink-soft); font-size: 10px; line-height: 1.4; }
  .map-profile-candidate-summary code { overflow-wrap: anywhere; }
  .map-profile-actions, .map-profile-form-actions { display: flex; align-items: center; flex-wrap: wrap; justify-content: flex-end; gap: 8px; }
  .map-profile-activation-confirm { display: flex; align-items: center; flex-wrap: wrap; justify-content: flex-end; gap: 8px; padding: 8px; border: 1px solid var(--line); border-radius: 7px; }
  .map-profile-activation-confirm p { margin: 0; color: var(--ink-soft); font-size: 10px; }
  .map-profile-form { display: grid; max-width: 720px; gap: 11px; }
  .map-profile-form fieldset { display: grid; gap: 8px; margin: 0; padding: 0; border: 0; }
  .map-profile-form legend, .map-profile-form fieldset > label { color: var(--ink-soft); font-size: 10px; font-weight: 700; }
  .map-profile-choice, .map-profile-check { display: flex; align-items: flex-start; gap: 8px; color: var(--ink-soft); font-size: 10px; line-height: 1.4; }
  .map-profile-choice span { display: grid; gap: 2px; }
  .map-profile-choice small, .map-profile-form label small { color: var(--ink-faint); font-size: 9px; font-weight: 500; }
  .map-profile-open-vector { margin-top: 5px !important; padding: 14px !important; border: 1px solid var(--line) !important; border-radius: 10px; background: color-mix(in srgb, var(--paper) 45%, transparent); }
  .map-profile-open-vector input[type='text'], .map-profile-open-vector input[type='url'], .map-profile-open-vector input[type='number'] { width: 100%; min-height: 39px; padding: 8px 10px; border: 1px solid var(--line); border-radius: 7px; color: var(--ink); background: transparent; font: inherit; }
  .map-profile-number-grid { display: grid; grid-template-columns: minmax(130px, 1fr) minmax(110px, 1fr); gap: 8px 10px; align-items: center; }
  .map-profile-number-grid label { color: var(--ink-soft); font-size: 10px; font-weight: 700; }
  .map-profile-number-grid input { min-width: 0; }
  .map-profile-disabled-body { margin: 0; padding: 11px; border-left: 3px solid var(--line-strong); border-radius: 0 8px 8px 0; color: var(--ink-soft); background: color-mix(in srgb, var(--paper) 52%, transparent); font-size: 11px; line-height: 1.5; }
  .map-profile-form-actions { justify-content: flex-start; margin-top: 4px; }
  .map-profile-form-actions .settings-note { margin: 0; }
  .map-profile-retry { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 11px; border: 1px solid var(--line-strong); border-radius: 8px; }
  .map-profile-retry .settings-note { margin: 0; }
  @media (max-width: 600px) {
    .map-profile-candidate { display: grid; gap: 10px; }
    .map-profile-actions { justify-content: flex-start; }
    .map-profile-actions button { flex: 1 1 110px; }
    .map-profile-number-grid { grid-template-columns: minmax(0, 1fr); }
    .map-profile-retry { align-items: flex-start; flex-direction: column; }
  }
</style>
