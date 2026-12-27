<script lang="ts">
  import { onMount } from 'svelte';

  import type { Membership } from './auth';
  import {
    cancelLibraryDerivativePreparation,
    createDerivativePreparationIdempotencyKey,
    getLibraryDerivativePreparation,
    getLibraryDerivativePreparationMeasurements,
    isLibraryDerivativePreparationActive,
    isLibraryDerivativePreparationExecutionActive,
    isLibraryDerivativePreparationReadinessActive,
    libraryDerivativePreparationErrorMessage,
    libraryDerivativePreparationReadinessLabel,
    libraryDerivativePreparationMeasurementsErrorMessage,
    retryLibraryDerivativePreparation,
    shouldPollLibraryDerivativePreparation,
    startLibraryDerivativePreparation,
    type LibraryDerivativePreparationMeasurements,
    type LibraryDerivativePreparationMode,
    type LibraryDerivativePreparationRun,
    type LibraryDerivativePreparationStatus
  } from './library-derivative-preparation';
  import type { PreparationStatusState } from './preparation-activity';

  const pollIntervalMs = 2000;
  const maximumPollRetryAttempts = 3;
  const maximumPollRetryDelayMs = 16000;

  let {
    membership,
    csrfToken,
    policyState,
    onstatuschange
  }: {
    membership: Membership;
    csrfToken: string;
    policyState: 'pending_activation' | 'active';
    onstatuschange?: (status: PreparationStatusState<LibraryDerivativePreparationStatus> | null) => void;
  } = $props();

  let status = $state<LibraryDerivativePreparationStatus | null>(null);
  let loading = $state(false);
  let actionPending = $state<'start' | 'cancel' | 'retry' | ''>('');
  let message = $state('');
  let errorMessage = $state('');
  let unavailable = $state(false);
  let preparationMode = $state<LibraryDerivativePreparationMode>('policy');
  let measurementsExpanded = $state(false);
  let measurementsLoading = $state(false);
  let measurements = $state<LibraryDerivativePreparationMeasurements | null>(null);
  let measurementsError = $state('');
  let disposed = false;
  let requestGeneration = 0;
  let pollTimer: ReturnType<typeof setTimeout> | undefined;
  let pollRetryAttempts = 0;
  let activeController: AbortController | undefined;
  let measurementsController: AbortController | undefined;
  let measurementsRequestGeneration = 0;
  let observedLibraryID: string | undefined;
  let observedPolicyState: 'pending_activation' | 'active' | undefined;
  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Non-reactive request/timer/DOM bookkeeping; visible state is published separately.
  const commandKeys = new Map<'start' | 'cancel' | 'retry', string>();

  const run = $derived(status?.run);
  const readiness = $derived(run?.readiness);
  const isBusy = $derived(loading || actionPending !== '');
  const policyIsActive = $derived(policyState === 'active');
  const canStart = $derived(
    Boolean(
      policyIsActive &&
        status &&
        (!run || run.state === 'completed' || run.state === 'cancelled' || run.state === 'superseded') &&
        !isLibraryDerivativePreparationReadinessActive(readiness) &&
        !isBusy
    )
  );
  const canCancel = $derived(
    Boolean(
      policyIsActive &&
        run &&
        (isLibraryDerivativePreparationActive(run) || readiness?.phase === 'capturing' || readiness?.phase === 'preparing') &&
        run.state !== 'cancel_requested' &&
        !isBusy
    )
  );
  const canRetry = $derived(Boolean(policyIsActive && (run?.state === 'dead' || readiness?.phase === 'dead') && !isBusy));
  const shownPreparationMode = $derived(canStart ? preparationMode : run?.preparation?.mode ?? 'policy');

  function publishStatus(nextStatus: PreparationStatusState<LibraryDerivativePreparationStatus> | null) {
    onstatuschange?.(nextStatus);
  }

  onMount(() => {
    disposed = false;
    if (policyState === 'active') void loadStatus();
    return () => {
      disposed = true;
      requestGeneration += 1;
      stopPolling();
      activeController?.abort();
      activeController = undefined;
      resetMeasurements();
      commandKeys.clear();
      preparationMode = 'policy';
      publishStatus(null);
    };
  });

  $effect(() => {
    const nextPolicyState = policyState;
    if (nextPolicyState !== 'active') {
      observedPolicyState = nextPolicyState;
      requestGeneration += 1;
      stopPolling();
      activeController?.abort();
      activeController = undefined;
      status = null;
      loading = false;
      actionPending = '';
      message = '';
      errorMessage = '';
      unavailable = false;
      resetMeasurements();
      commandKeys.clear();
      publishStatus(null);
      return;
    }
    const policyWasInactive = observedPolicyState !== undefined && observedPolicyState !== 'active';
    observedPolicyState = 'active';
    if (policyWasInactive && !disposed) void loadStatus();
  });

  $effect(() => {
    const nextLibraryID = membership.library_id;
    if (observedLibraryID === undefined) {
      observedLibraryID = nextLibraryID;
      return;
    }
    if (nextLibraryID !== observedLibraryID) {
      observedLibraryID = nextLibraryID;
      requestGeneration += 1;
      stopPolling();
      activeController?.abort();
      activeController = undefined;
      status = null;
      loading = false;
      actionPending = '';
      message = '';
      errorMessage = '';
      unavailable = false;
      preparationMode = 'policy';
      commandKeys.clear();
      publishStatus(null);
      if (!disposed && policyIsActive) void loadStatus();
      resetMeasurements();
    }
  });

  function stopPolling() {
    if (pollTimer !== undefined) clearTimeout(pollTimer);
    pollTimer = undefined;
  }

  function requestIsCurrent(generation: number) {
    return !disposed && policyIsActive && requestGeneration === generation;
  }

  function beginRequest() {
    requestGeneration += 1;
    stopPolling();
    activeController?.abort();
    activeController = new AbortController();
    return { generation: requestGeneration, signal: activeController.signal };
  }

  function resetMeasurements() {
    measurementsRequestGeneration += 1;
    measurementsController?.abort();
    measurementsController = undefined;
    measurementsExpanded = false;
    measurementsLoading = false;
    measurements = null;
    measurementsError = '';
  }

  function beginMeasurementsRequest() {
    measurementsRequestGeneration += 1;
    measurementsController?.abort();
    measurementsController = new AbortController();
    return {
      generation: measurementsRequestGeneration,
      libraryID: membership.library_id,
      signal: measurementsController.signal
    };
  }

  function measurementsRequestIsCurrent(generation: number, libraryID: string) {
    return !disposed && policyIsActive && measurementsExpanded &&
      membership.library_id === libraryID && measurementsRequestGeneration === generation;
  }

  async function loadMeasurements() {
    if (!policyIsActive || disposed || !measurementsExpanded || measurementsLoading) return;
    const request = beginMeasurementsRequest();
    measurementsLoading = true;
    measurementsError = '';
    try {
      const nextMeasurements = await getLibraryDerivativePreparationMeasurements(
        request.libraryID,
        fetch,
        request.signal
      );
      if (!measurementsRequestIsCurrent(request.generation, request.libraryID)) return;
      measurements = nextMeasurements;
    } catch (error) {
      if (!measurementsRequestIsCurrent(request.generation, request.libraryID)) return;
      measurements = null;
      measurementsError = libraryDerivativePreparationMeasurementsErrorMessage(error);
    } finally {
      if (measurementsRequestIsCurrent(request.generation, request.libraryID)) measurementsLoading = false;
    }
  }

  function toggleMeasurements() {
    if (!policyIsActive || disposed) return;
    measurementsExpanded = !measurementsExpanded;
    if (measurementsExpanded) {
      if (!measurements && !measurementsError) void loadMeasurements();
      return;
    }
    measurementsRequestGeneration += 1;
    measurementsController?.abort();
    measurementsController = undefined;
    measurementsLoading = false;
  }

  function canPoll(nextStatus: LibraryDerivativePreparationStatus | null) {
    return Boolean(
      policyIsActive &&
        shouldPollLibraryDerivativePreparation(nextStatus) &&
        !actionPending &&
        !disposed
    );
  }

  function schedulePoll(nextStatus: LibraryDerivativePreparationStatus) {
    stopPolling();
    pollRetryAttempts = 0;
    if (!canPoll(nextStatus)) return;
    const generation = requestGeneration;
    pollTimer = setTimeout(() => void refreshStatus(generation), pollIntervalMs);
  }

  function schedulePollRetry(generation: number) {
    stopPolling();
    if (!requestIsCurrent(generation) || !canPoll(status) || pollRetryAttempts >= maximumPollRetryAttempts) return;
    pollRetryAttempts += 1;
    const delay = Math.min(pollIntervalMs * 2 ** pollRetryAttempts, maximumPollRetryDelayMs);
    pollTimer = setTimeout(() => void refreshStatus(generation), delay);
  }

  function applyStatus(nextStatus: LibraryDerivativePreparationStatus) {
    status = nextStatus;
    unavailable = false;
    publishStatus({ state: 'ready', status: nextStatus });
    schedulePoll(nextStatus);
  }

  async function loadStatus() {
    if (!policyIsActive || disposed) return;
    const request = beginRequest();
    publishStatus({ state: 'loading' });
    loading = true;
    errorMessage = '';
    try {
      const nextStatus = await getLibraryDerivativePreparation(membership.library_id, fetch, request.signal);
      if (!requestIsCurrent(request.generation)) return;
      applyStatus(nextStatus);
    } catch (error) {
      if (!requestIsCurrent(request.generation)) return;
      if (isUnavailable(error)) {
        unavailable = true;
        status = null;
        publishStatus({ state: 'unavailable' });
        stopPolling();
      }
      if (!isUnavailable(error)) publishStatus({ state: 'unavailable' });
      errorMessage = libraryDerivativePreparationErrorMessage(error);
    } finally {
      if (requestIsCurrent(request.generation)) loading = false;
    }
  }

  async function refreshStatus(scheduledGeneration: number) {
    if (!requestIsCurrent(scheduledGeneration) || actionPending || !policyIsActive) return;
    const request = beginRequest();
    try {
      const nextStatus = await getLibraryDerivativePreparation(membership.library_id, fetch, request.signal);
      if (!requestIsCurrent(request.generation)) return;
      applyStatus(nextStatus);
      errorMessage = '';
    } catch (error) {
      if (!requestIsCurrent(request.generation)) return;
      if (isUnavailable(error)) {
        unavailable = true;
        status = null;
        publishStatus({ state: 'unavailable' });
        stopPolling();
      } else {
        publishStatus({ state: 'unavailable' });
        errorMessage = libraryDerivativePreparationErrorMessage(error);
        schedulePollRetry(request.generation);
      }
    }
  }

  async function action(kind: 'start' | 'cancel' | 'retry') {
    if (!status || actionPending || !policyIsActive) return;
    if (kind === 'start' && !canStart) return;
    if (kind === 'cancel' && !canCancel) return;
    if (kind === 'retry' && !canRetry) return;
    const request = beginRequest();
    publishStatus({ state: 'loading' });
    actionPending = kind;
    errorMessage = '';
    message = '';
    const idempotencyKey = commandKeys.get(kind) ?? createDerivativePreparationIdempotencyKey();
    commandKeys.set(kind, idempotencyKey);
    try {
      const options = {
        signal: request.signal,
        idempotencyKey,
        ...(kind === 'start' ? { preparationMode } : {})
      };
      const nextStatus =
        kind === 'start'
          ? await startLibraryDerivativePreparation(membership.library_id, status.generation, csrfToken, options)
          : kind === 'cancel'
            ? await cancelLibraryDerivativePreparation(membership.library_id, status.generation, csrfToken, options)
            : await retryLibraryDerivativePreparation(membership.library_id, status.generation, csrfToken, options);
      if (!requestIsCurrent(request.generation)) return;
      commandKeys.delete(kind);
      applyStatus(nextStatus);
      message = kind === 'start'
        ? 'Historical image preparation was queued.'
        : kind === 'cancel'
          ? 'Cancellation was requested. Already scheduled image work remains independently fenced.'
          : 'Historical image preparation was queued again.';
    } catch (error) {
      if (!requestIsCurrent(request.generation)) return;
      if (isUnavailable(error)) {
        unavailable = true;
        status = null;
        publishStatus({ state: 'unavailable' });
        stopPolling();
      }
      if (!isUnavailable(error) && !isConflict(error)) publishStatus({ state: 'unavailable' });
      errorMessage = libraryDerivativePreparationErrorMessage(error, kind);
      if (isConflict(error)) {
        commandKeys.delete(kind);
        actionPending = '';
        await loadStatus();
        if (!disposed && policyIsActive) message = 'The current server state was reloaded.';
      }
    } finally {
      if (requestIsCurrent(request.generation)) {
        actionPending = '';
        if (status) schedulePoll(status);
      }
    }
  }

  function isConflict(error: unknown) {
    return error instanceof Error && 'status' in error && (error as { status?: unknown }).status === 409;
  }

  function isUnavailable(error: unknown) {
    return error instanceof Error && 'status' in error &&
      ((error as { status?: unknown }).status === 403 ||
        (error as { status?: unknown }).status === 404 ||
        (error as { status?: unknown }).status === 503 ||
        ('code' in error && (error as { code?: unknown }).code === 'derivative_preparation_unavailable'));
  }

  function runStatusLabel(nextRun?: LibraryDerivativePreparationRun) {
    if (!nextRun) return 'No historical image-preparation run has been started.';
    switch (nextRun.state) {
      case 'queued': return 'Queued for bounded historical-image preparation.';
      case 'freezing': return 'Freezing the currently eligible historical photos.';
      case 'scheduling': return 'Scheduling exact browser-image requests.';
      case 'cancel_requested': return 'Cancellation requested; the current bounded batch will finish safely.';
      case 'completed': return 'Scheduling completed; image generation may still be in progress.';
      case 'cancelled': return 'Preparation cancelled. Already scheduled image work remains unchanged.';
      case 'dead': return 'Preparation stopped after bounded retries. Retry the frozen workset.';
      case 'superseded': return 'Preparation stopped because image-preparation settings changed. Start it again.';
    }
  }

  function executionActivityMessage(nextRun: LibraryDerivativePreparationRun) {
    const execution = nextRun.execution;
    if (!execution) return '';
    if (execution.state === 'refreshing') {
      return 'Refreshing rendering activity after a library/source change. Counts remain zero while the durable projection refreshes; no photo readiness is claimed.';
    }
    if (isLibraryDerivativePreparationExecutionActive(execution)) {
      return isLibraryDerivativePreparationActive(nextRun)
        ? 'Browser-image requests are being scheduled and rendered; these aggregate counts do not claim that any photo is ready.'
        : 'Scheduling is complete, but browser-image rendering is still in progress; these aggregate counts do not claim that any photo is ready.';
    }
    if (execution.failed > 0 || execution.superseded > 0) {
      return 'Some browser-image requests failed or were superseded; this status does not claim that any photo is ready.';
    }
    return 'Browser-image rendering work is complete for the scheduled requests; photo readiness is checked separately when viewed.';
  }

  function readinessPhaseLabel() {
    switch (readiness?.phase) {
      case 'capturing': return 'Capturing';
      case 'preparing': return 'Preparing';
      case 'completed': return 'Ready';
      case 'completed_with_issues': return 'Needs attention';
      case 'cancelled': return 'Cancelled';
      case 'superseded': return 'Changed';
      case 'dead': return 'Stopped';
    }
    return '';
  }

  function changePreparationMode(event: Event) {
    preparationMode = (event.currentTarget as HTMLSelectElement).value as LibraryDerivativePreparationMode;
    commandKeys.delete('start');
  }
</script>

<article
  id={`library-derivative-preparation-panel-${membership.library_id}`}
  class="settings-card library-derivative-preparation-card"
  aria-labelledby={`library-derivative-preparation-${membership.library_id}`}
  tabindex="-1"
>
  <header class="library-derivative-preparation-heading">
    <div>
      <span class="eyebrow">Historical image preparation</span>
      <h2 id={`library-derivative-preparation-${membership.library_id}`}>Prepare historical photos</h2>
    </div>
  </header>

  <p class="settings-note library-derivative-preparation-intro">
    Capture eligible photos, prepare useful previews, then add the selected formats. This runs on the server after you leave the page. Originals stay unchanged. Changes to access or image preparation can stop the run.
  </p>

  <div class="library-derivative-preparation-choice">
    <label for={`preparation-mode-${membership.library_id}`}>Preparation approach</label>
    <select
      id={`preparation-mode-${membership.library_id}`}
      value={shownPreparationMode}
      onchange={changePreparationMode}
      disabled={!canStart}
      aria-describedby={`preparation-mode-help-${membership.library_id}`}
    >
      <option value="policy">Current image policy</option>
      <option value="single_preview_quick">One JPEG preview first (experimental)</option>
      <option value="single_preview_direct">Chosen format first (experimental)</option>
    </select>
    <p id={`preparation-mode-help-${membership.library_id}`} class="settings-note">
      {#if shownPreparationMode === 'single_preview_quick'}
        Start with one full-frame 768 px JPEG per photo. After this captured group has initial previews or accounted failures, add its selected formats. JPEG previews remain stored in this preview build.
      {:else if shownPreparationMode === 'single_preview_direct'}
        Start with one full-frame 768 px preview in your chosen format. Add the remaining policy outputs after this captured group’s initial pass. Your policy and later processing may still require JPEGs.
      {:else}
        Use the current image policy. Each photo can move on to its selected formats as soon as its initial previews are ready.
      {/if}
    </p>
  </div>

  {#if loading}
    <p class="settings-note" role="status" aria-live="polite">Loading historical image-preparation status…</p>
  {:else if unavailable}
    <p class="settings-note" role="status" aria-live="polite">Historical image preparation is currently unavailable.</p>
  {:else if status}
    <p class="library-derivative-preparation-current" role="status" aria-live="polite">{readiness ? libraryDerivativePreparationReadinessLabel(readiness) : runStatusLabel(run)}</p>
  {/if}

  {#if message}<p class="form-message success" role="status">{message}</p>{/if}
  {#if errorMessage}
    <div class="library-derivative-preparation-error">
      <p class="form-message error" role="alert">{errorMessage}</p>
      <button class="quiet-action" type="button" onclick={() => void loadStatus()} disabled={isBusy || !policyIsActive}>Reload preparation status</button>
    </div>
  {/if}

  {#if run}
    <section class="library-derivative-preparation-progress" aria-label="Historical image preparation progress" aria-live="polite">
      <div class="library-derivative-preparation-progress-heading">
        <div>
          <span class="eyebrow">{readiness ? 'Preview readiness' : 'Aggregate scheduling'}</span>
          <strong>{readiness ? readiness.cohort_closed ? `${readiness.total} captured photos` : 'Capturing this group' : runStatusLabel(run)}</strong>
        </div>
        <span class="library-derivative-preparation-state">{readiness ? readinessPhaseLabel() : run.state}</span>
      </div>
      {#if readiness}
        {#if readiness.state === 'clean'}
          <dl class="library-derivative-preparation-readiness" aria-label="Published photo readiness">
            <div><dt>Initial previews ready</dt><dd><strong>{readiness.initial_ready}</strong><span>of {readiness.total} captured photos</span></dd></div>
            <div><dt>Selected formats ready</dt><dd><strong>{readiness.final_ready}</strong><span>of {readiness.total} captured photos</span></dd></div>
          </dl>
          <p class="settings-note">{readiness.pending} waiting · {readiness.failed} need retry · {readiness.stale} changed or no longer eligible.</p>
          {#if !readiness.cohort_closed}<p class="settings-note">These are lower bounds while the group is captured. New arrivals after this run’s cutoff belong to a later group.</p>{/if}
        {:else}
          <p class="settings-note">Current readiness is being checked. Previous counts are withheld while the captured group is revalidated.</p>
        {/if}
        <details class="library-derivative-preparation-explanation">
          <summary>How this preparation works</summary>
          {#if run.preparation}
          <p class="settings-note">{run.preparation.mode === 'single_preview_quick' ? 'One JPEG preview first.' : 'Chosen format first.'} {run.preparation.initial_pass_complete ? 'The initial pass is accounted for; remaining selected outputs can now be prepared.' : 'Remaining automatic outputs wait for this captured group’s initial pass. Failed or changed photos are accounted for so they do not hold up the others.'} Opening a photo can request its larger preview immediately.</p>
          <p class="settings-note">Recent automatic preparation pauses during the initial pass; already issued work may finish. A matching output is reused. This choice applies to this run, and retry keeps it.</p>
          {:else}
          <p class="settings-note">Each photo moves on after all of its initial previews are published. Selected formats follow at lower priority; another photo’s failure does not hold it back. A preview already matching the selected output is created once and counts in both stages.</p>
          <p class="settings-note">This explicit run follows the image policy for its captured group. Recent-photo settings remain separate. Cancel stops adding work; jobs already issued may finish. A new run reuses valid outputs and can retry current failures.</p>
          {/if}
        </details>
      {/if}
      <details class="library-derivative-preparation-diagnostics" open={!readiness}>
        <summary>Scheduling and rendering details</summary>
      <dl class="library-derivative-preparation-counts">
        <div><dt>Examined</dt><dd>{run.progress.examined}</dd></div>
        <div><dt>Frozen</dt><dd>{run.progress.frozen}</dd></div>
        <div><dt>Processed</dt><dd>{run.progress.processed}</dd></div>
        <div><dt>Scheduled</dt><dd>{run.progress.scheduled}</dd></div>
        <div><dt>Already ready</dt><dd>{run.progress.already_ready}</dd></div>
        <div><dt>Stale</dt><dd>{run.progress.stale}</dd></div>
        <div><dt>Ineligible</dt><dd>{run.progress.ineligible}</dd></div>
      </dl>
      {#if run.execution}
        <dl class="library-derivative-preparation-execution" aria-label="Aggregate browser-image rendering activity">
          <div><dt>Rendering activity state</dt><dd>{run.execution.state}</dd></div>
          <div><dt>Queued rendering</dt><dd>{run.execution.queued}</dd></div>
          <div><dt>Running rendering</dt><dd>{run.execution.running}</dd></div>
          <div><dt>Partial rendering</dt><dd>{run.execution.partial}</dd></div>
          <div><dt>Completed rendering</dt><dd>{run.execution.completed}</dd></div>
          <div><dt>Failed rendering</dt><dd>{run.execution.failed}</dd></div>
          <div><dt>Superseded rendering</dt><dd>{run.execution.superseded}</dd></div>
        </dl>
        <p class="settings-note library-derivative-preparation-execution-note">{executionActivityMessage(run)}</p>
      {/if}
      {#if run.state === 'completed'}
        <p class="settings-note">The bounded scheduling pass is complete. Rendering activity above is separate from scheduling and does not claim that photos are ready.</p>
      {:else if run.state === 'freezing'}
        <p class="settings-note">The workset is bounded and resumable. Examined and frozen are lower bounds until the freeze closes.</p>
      {/if}
      </details>
      {#if canCancel || run.state === 'cancel_requested'}
        <button class="quiet-action" type="button" onclick={() => void action('cancel')} disabled={!canCancel || actionPending !== ''}>
          {actionPending === 'cancel' ? 'Cancelling…' : run.state === 'cancel_requested' ? 'Cancellation requested' : 'Cancel preparation'}
        </button>
      {:else if canRetry}
        <button class="secondary-action" type="button" onclick={() => void action('retry')} disabled={isBusy}>
          {actionPending === 'retry' ? 'Retrying…' : 'Retry preparation'}
        </button>
      {/if}
    </section>
  {/if}

  <section class="library-derivative-preparation-measurements" aria-labelledby={`library-derivative-preparation-measurements-toggle-${membership.library_id}`}>
    <button
      class="quiet-action library-derivative-preparation-measurements-toggle"
      type="button"
      id={`library-derivative-preparation-measurements-toggle-${membership.library_id}`}
      aria-expanded={measurementsExpanded}
      aria-controls={`library-derivative-preparation-measurements-panel-${membership.library_id}`}
      onclick={toggleMeasurements}
      disabled={!policyIsActive}
    >
      {measurementsExpanded ? 'Hide observed rendering measurements' : 'Show observed rendering measurements'}
    </button>

    {#if measurementsExpanded}
      <div
        id={`library-derivative-preparation-measurements-panel-${membership.library_id}`}
        class="library-derivative-preparation-measurements-panel"
        aria-labelledby={`library-derivative-preparation-measurements-heading-${membership.library_id}`}
      >
        <div class="library-derivative-preparation-measurements-heading">
          <div>
            <span class="eyebrow" id={`library-derivative-preparation-measurements-heading-${membership.library_id}`}>Observed rendering measurements</span>
            <strong>Evidence from completed historical rendering work</strong>
          </div>
          <button class="quiet-action" type="button" onclick={() => void loadMeasurements()} disabled={measurementsLoading || !policyIsActive}>
            {measurementsLoading ? 'Loading measurements…' : 'Refresh measurements'}
          </button>
        </div>

        {#if measurementsLoading}
          <p class="settings-note" role="status" aria-live="polite">Loading observed rendering measurements…</p>
        {:else if measurementsError}
          <div class="library-derivative-preparation-measurements-error">
            <p class="form-message error" role="alert">{measurementsError}</p>
            <button class="quiet-action" type="button" onclick={() => void loadMeasurements()} disabled={measurementsLoading || !policyIsActive}>Retry measurements</button>
          </div>
        {:else if measurements?.state === 'unavailable'}
          <p class="settings-note" role="status">No eligible completed rendering measurements are available yet; this is not an estimate.</p>
        {:else if measurements?.state === 'observed'}
          <div class="library-derivative-preparation-measurements-observed">
            <p class="settings-note">These observations describe logical published output bytes, queue wait, and worker elapsed time. They are not an ETA, CPU measurement, or capacity promise.</p>
            <dl class="library-derivative-preparation-measurement-summary">
              <div><dt>Logical published output bytes</dt><dd>{measurements.published_output_bytes}</dd></div>
              <div><dt>Completed operations</dt><dd>{measurements.completed_operations}</dd></div>
              <div><dt>Failed operations</dt><dd>{measurements.failed_operations}</dd></div>
            </dl>
            <div class="library-derivative-preparation-measurement-distributions">
              <section aria-labelledby={`library-derivative-preparation-queue-wait-${membership.library_id}`}>
                <h3 id={`library-derivative-preparation-queue-wait-${membership.library_id}`}>Queue wait</h3>
                <dl>
                  <div><dt>Observed p50</dt><dd>{measurements.queue_wait.p50_ms} ms</dd></div>
                  <div><dt>Observed p95</dt><dd>{measurements.queue_wait.p95_ms} ms</dd></div>
                  <div><dt>Sample count</dt><dd>{measurements.queue_wait.samples}</dd></div>
                </dl>
              </section>
              <section aria-labelledby={`library-derivative-preparation-worker-elapsed-${membership.library_id}`}>
                <h3 id={`library-derivative-preparation-worker-elapsed-${membership.library_id}`}>Worker elapsed</h3>
                <dl>
                  <div><dt>Observed p50</dt><dd>{measurements.worker_elapsed.p50_ms} ms</dd></div>
                  <div><dt>Observed p95</dt><dd>{measurements.worker_elapsed.p95_ms} ms</dd></div>
                  <div><dt>Sample count</dt><dd>{measurements.worker_elapsed.samples}</dd></div>
                </dl>
              </section>
            </div>
          </div>
        {/if}
      </div>
    {/if}
  </section>

  {#if canStart}
    <button class="primary-action" type="button" onclick={() => void action('start')} disabled={isBusy}>
      {actionPending === 'start' ? 'Starting preparation…' : run ? 'Prepare historical photos again' : 'Prepare historical photos'}
    </button>
  {/if}
</article>

<style>
  .library-derivative-preparation-choice {
    display: grid;
    gap: 8px;
    max-width: 640px;
  }

  .library-derivative-preparation-choice label {
    font-size: 13px;
    color: var(--ink);
  }

  .library-derivative-preparation-choice select {
    width: 100%;
    min-width: 0;
    padding: 10px 12px;
    border: 1px solid var(--line);
    border-radius: 8px;
    color: var(--ink);
    background: var(--paper);
    font: inherit;
  }

  .library-derivative-preparation-choice select:focus-visible {
    outline: 2px solid var(--ink-soft);
    outline-offset: 3px;
  }

  .library-derivative-preparation-choice p {
    margin: 0;
    line-height: 1.55;
  }

  .library-derivative-preparation-card,
  .library-derivative-preparation-progress,
  .library-derivative-preparation-error,
  .library-derivative-preparation-measurements,
  .library-derivative-preparation-measurements-panel,
  .library-derivative-preparation-measurements-error,
  .library-derivative-preparation-measurements-observed {
    display: grid;
    gap: 14px;
  }

  .library-derivative-preparation-heading,
  .library-derivative-preparation-progress-heading {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 14px;
  }

  .library-derivative-preparation-heading > div,
  .library-derivative-preparation-progress-heading > div {
    display: grid;
    gap: 4px;
  }

  .library-derivative-preparation-heading h2 {
    margin: 0;
    font-family: Georgia, 'Times New Roman', serif;
    font-size: 17px;
    font-weight: 500;
  }

  .library-derivative-preparation-intro,
  .library-derivative-preparation-current,
  .library-derivative-preparation-progress .settings-note {
    margin: 0;
    line-height: 1.55;
  }

  .library-derivative-preparation-current {
    color: var(--ink-soft);
    font-size: 11px;
  }

  .library-derivative-preparation-progress {
    padding: 14px;
    border: 1px solid var(--line);
    border-radius: 11px;
    background: color-mix(in srgb, var(--paper) 48%, transparent);
  }

  .library-derivative-preparation-readiness {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 24px;
    margin: 4px 0;
  }

  .library-derivative-preparation-readiness > div,
  .library-derivative-preparation-readiness dd {
    display: grid;
    gap: 8px;
    margin: 0;
  }

  .library-derivative-preparation-readiness dt {
    color: var(--ink-soft);
    font-size: 13px;
    line-height: 1.5;
  }

  .library-derivative-preparation-readiness strong {
    color: var(--ink);
    font-family: Georgia, 'Times New Roman', serif;
    font-size: 30px;
    font-weight: 400;
    overflow-wrap: anywhere;
  }

  .library-derivative-preparation-readiness span {
    color: var(--ink-soft);
    font-size: 12px;
    line-height: 1.5;
  }

  .library-derivative-preparation-explanation,
  .library-derivative-preparation-diagnostics {
    padding-top: 14px;
    border-top: 1px solid var(--line);
  }

  .library-derivative-preparation-explanation summary,
  .library-derivative-preparation-diagnostics summary {
    box-sizing: border-box;
    min-height: 44px;
    padding: 10px 0;
    color: var(--ink);
    cursor: pointer;
    font-size: 13px;
    line-height: 1.6;
  }

  .library-derivative-preparation-explanation p {
    margin: 12px 0 0 !important;
  }

  .library-derivative-preparation-progress-heading > div > strong {
    font-size: 12px;
  }

  .library-derivative-preparation-state {
    padding: 5px 8px;
    border-radius: 999px;
    color: var(--purple-deep);
    background: var(--purple-soft);
    font-size: 8px;
    font-weight: 800;
    letter-spacing: 0.04em;
    text-transform: uppercase;
  }

  .library-derivative-preparation-counts {
    display: grid;
    grid-template-columns: repeat(4, minmax(0, 1fr));
    gap: 8px;
    margin: 0;
  }

  .library-derivative-preparation-counts > div {
    display: grid;
    gap: 3px;
    min-width: 0;
    padding: 8px;
    border: 1px solid var(--line);
    border-radius: 8px;
    background: color-mix(in srgb, var(--paper) 78%, transparent);
  }

  .library-derivative-preparation-counts dt {
    color: var(--ink-faint);
    font-size: 8px;
    font-weight: 700;
    text-transform: uppercase;
  }

  .library-derivative-preparation-counts dd {
    margin: 0;
    color: var(--ink);
    font-size: 12px;
    font-weight: 800;
  }

  .library-derivative-preparation-execution {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 8px;
    margin: 0;
    padding-top: 10px;
    border-top: 1px solid var(--line);
  }

  .library-derivative-preparation-execution > div {
    display: grid;
    gap: 3px;
    min-width: 0;
    padding: 8px;
    border: 1px solid var(--line);
    border-radius: 8px;
    background: color-mix(in srgb, var(--paper) 78%, transparent);
  }

  .library-derivative-preparation-execution dt {
    color: var(--ink-faint);
    font-size: 8px;
    font-weight: 700;
    text-transform: uppercase;
  }

  .library-derivative-preparation-execution dd {
    margin: 0;
    color: var(--ink);
    font-size: 12px;
    font-weight: 800;
  }

  .library-derivative-preparation-execution-note {
    margin: 0;
  }

  .library-derivative-preparation-measurements {
    padding-top: 2px;
    border-top: 1px solid var(--line);
  }

  .library-derivative-preparation-measurements-toggle {
    justify-self: start;
  }

  .library-derivative-preparation-measurements-panel {
    padding: 14px;
    border: 1px solid var(--line);
    border-radius: 11px;
    background: color-mix(in srgb, var(--paper) 48%, transparent);
  }

  .library-derivative-preparation-measurements-heading {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 14px;
  }

  .library-derivative-preparation-measurements-heading > div {
    display: grid;
    gap: 4px;
  }

  .library-derivative-preparation-measurements-heading strong {
    font-size: 12px;
  }

  .library-derivative-preparation-measurement-summary,
  .library-derivative-preparation-measurement-distributions dl {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 8px;
    margin: 0;
  }

  .library-derivative-preparation-measurement-summary > div,
  .library-derivative-preparation-measurement-distributions dl > div {
    display: grid;
    gap: 3px;
    min-width: 0;
    padding: 8px;
    border: 1px solid var(--line);
    border-radius: 8px;
    background: color-mix(in srgb, var(--paper) 78%, transparent);
  }

  .library-derivative-preparation-measurement-summary dt,
  .library-derivative-preparation-measurement-distributions dt {
    color: var(--ink-faint);
    font-size: 8px;
    font-weight: 700;
    text-transform: uppercase;
  }

  .library-derivative-preparation-measurement-summary dd,
  .library-derivative-preparation-measurement-distributions dd {
    margin: 0;
    color: var(--ink);
    font-size: 12px;
    font-weight: 800;
    overflow-wrap: anywhere;
  }

  .library-derivative-preparation-measurement-distributions {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 14px;
  }

  .library-derivative-preparation-measurement-distributions section {
    display: grid;
    gap: 8px;
  }

  .library-derivative-preparation-measurement-distributions h3 {
    margin: 0;
    color: var(--ink-soft);
    font-size: 11px;
  }

  @media (max-width: 620px) {
    .library-derivative-preparation-heading,
    .library-derivative-preparation-progress-heading {
      flex-direction: column;
    }

    .library-derivative-preparation-counts {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }

    .library-derivative-preparation-execution {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }

    .library-derivative-preparation-measurements-heading {
      flex-direction: column;
    }

    .library-derivative-preparation-measurement-distributions {
      grid-template-columns: minmax(0, 1fr);
    }

    .library-derivative-preparation-measurement-summary,
    .library-derivative-preparation-measurement-distributions dl {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }
  }
</style>
