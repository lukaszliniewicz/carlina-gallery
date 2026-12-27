<script lang="ts">
  import { onMount } from 'svelte';

  import type { Membership } from './auth';
  import {
    cancelCaptureDateCandidateBackfill,
    captureDateCandidateBackfillErrorMessage,
    getCaptureDateCandidateBackfillStatus,
    retryCaptureDateCandidateBackfill,
    startCaptureDateCandidateBackfill,
    type CaptureDateCandidateBackfillRun,
    type CaptureDateCandidateBackfillStatus
  } from './capture-date-candidate-backfill';
  import { createIdempotencyKey } from './capture-date-correction';

  const pollIntervalMs = 2000;
  const maximumPollRetryAttempts = 3;
  const maximumPollRetryDelayMs = 16000;

  let {
    membership,
    csrfToken
  }: { membership: Membership; csrfToken: string } = $props();

  let status = $state<CaptureDateCandidateBackfillStatus | null>(null);
  let loading = $state(false);
  let actionPending = $state<'start' | 'cancel' | 'retry' | ''>('');
  let message = $state('');
  let errorMessage = $state('');
  let disposed = false;
  let requestGeneration = 0;
  let pollTimer: ReturnType<typeof setTimeout> | undefined;
  let pollRetryAttempts = 0;

  const run = $derived(status?.run);
  const isBusy = $derived(loading || actionPending !== '');
  const canStart = $derived(
    Boolean(
      status &&
        (!run || run.status === 'completed' || run.status === 'cancelled') &&
        !isBusy
    )
  );
  const canCancel = $derived(
    Boolean(
      status &&
        run &&
        (run.status === 'queued' ||
          run.status === 'freezing' ||
          run.status === 'publishing' ||
          run.status === 'dead') &&
        !isBusy
    )
  );
  const canRetry = $derived(Boolean(status && run?.status === 'dead' && !isBusy));

  onMount(() => {
    disposed = false;
    void loadStatus();
    return () => {
      disposed = true;
      requestGeneration += 1;
      stopPolling();
    };
  });

  function stopPolling() {
    if (pollTimer !== undefined) clearTimeout(pollTimer);
    pollTimer = undefined;
  }

  function requestIsCurrent(generation: number) {
    return !disposed && requestGeneration === generation;
  }

  function beginRequest() {
    requestGeneration += 1;
    stopPolling();
    return requestGeneration;
  }

  function canPoll(nextStatus: CaptureDateCandidateBackfillStatus | null) {
    const nextRun = nextStatus?.run;
    return Boolean(
      nextRun &&
        !actionPending &&
        !disposed &&
        (nextRun.status === 'queued' ||
          nextRun.status === 'freezing' ||
          nextRun.status === 'publishing' ||
          nextRun.status === 'cancelling')
    );
  }

  function schedulePoll(nextStatus: CaptureDateCandidateBackfillStatus) {
    stopPolling();
    pollRetryAttempts = 0;
    if (!canPoll(nextStatus)) return;
    const generation = requestGeneration;
    pollTimer = setTimeout(() => void refreshStatus(generation), pollIntervalMs);
  }

  function schedulePollRetry(generation: number) {
    stopPolling();
    if (!requestIsCurrent(generation) || !canPoll(status) || pollRetryAttempts >= maximumPollRetryAttempts) {
      return;
    }
    pollRetryAttempts += 1;
    const delay = Math.min(pollIntervalMs * 2 ** pollRetryAttempts, maximumPollRetryDelayMs);
    pollTimer = setTimeout(() => void refreshStatus(generation), delay);
  }

  function applyStatus(nextStatus: CaptureDateCandidateBackfillStatus) {
    status = nextStatus;
    schedulePoll(nextStatus);
  }

  async function loadStatus() {
    const generation = beginRequest();
    loading = true;
    errorMessage = '';
    try {
      const nextStatus = await getCaptureDateCandidateBackfillStatus(membership.library_id);
      if (!requestIsCurrent(generation)) return;
      applyStatus(nextStatus);
      errorMessage = '';
    } catch (error) {
      if (!requestIsCurrent(generation)) return;
      errorMessage = captureDateCandidateBackfillErrorMessage(error);
      schedulePollRetry(generation);
    } finally {
      if (requestIsCurrent(generation)) loading = false;
    }
  }

  async function refreshStatus(scheduledGeneration: number) {
    if (!requestIsCurrent(scheduledGeneration) || actionPending) return;
    const generation = beginRequest();
    try {
      const nextStatus = await getCaptureDateCandidateBackfillStatus(membership.library_id);
      if (!requestIsCurrent(generation)) return;
      applyStatus(nextStatus);
      errorMessage = '';
    } catch (error) {
      if (!requestIsCurrent(generation)) return;
      errorMessage = captureDateCandidateBackfillErrorMessage(error);
      schedulePollRetry(generation);
    }
  }

  async function action(kind: 'start' | 'cancel' | 'retry') {
    if (!status || actionPending) return;
    if (kind === 'start' && !canStart) return;
    if (kind === 'cancel' && !canCancel) return;
    if (kind === 'retry' && !canRetry) return;
    const generation = beginRequest();
    actionPending = kind;
    errorMessage = '';
    message = '';
    try {
      // This key is created once for this one in-flight action and is never
      // persisted or reused after the request completes.
      const idempotencyKey = createIdempotencyKey();
      const nextStatus =
        kind === 'start'
          ? await startCaptureDateCandidateBackfill(
              membership.library_id,
              status.generation,
              csrfToken,
              fetch,
              idempotencyKey
            )
          : kind === 'cancel'
            ? await cancelCaptureDateCandidateBackfill(
                membership.library_id,
                status.generation,
                csrfToken,
                fetch,
                idempotencyKey
              )
            : await retryCaptureDateCandidateBackfill(
                membership.library_id,
                status.generation,
                csrfToken,
                fetch,
                idempotencyKey
              );
      if (!requestIsCurrent(generation)) return;
      applyStatus(nextStatus);
      message =
        kind === 'start'
          ? 'Historical candidate repair was queued.'
          : kind === 'cancel'
            ? 'Cancellation was requested for the candidate repair.'
            : 'The candidate repair was queued again.';
    } catch (error) {
      if (!requestIsCurrent(generation)) return;
      errorMessage = captureDateCandidateBackfillErrorMessage(error, kind);
      if (isConflict(error)) {
        actionPending = '';
        await loadStatus();
        if (!disposed) message = 'The current server state was reloaded.';
      }
    } finally {
      if (requestIsCurrent(generation)) {
        actionPending = '';
        if (status) schedulePoll(status);
      }
    }
  }

  function isConflict(error: unknown) {
    return (
      error instanceof Error &&
      'status' in error &&
      (error as { status?: unknown }).status === 409
    );
  }

  function runStatusLabel(nextRun?: CaptureDateCandidateBackfillRun) {
    if (!nextRun) return 'No repair run has been started.';
    switch (nextRun.status) {
      case 'queued':
        return 'Queued for the next bounded worker batch.';
      case 'freezing':
        return 'Freezing the eligible revision workset.';
      case 'publishing':
        return 'Publishing only still-authoritative candidate facts.';
      case 'cancelling':
        return 'Cancellation requested; the current bounded batch will finish safely.';
      case 'completed':
        return 'Repair completed.';
      case 'cancelled':
        return 'Repair cancelled. Already-published immutable facts remain; no fact or policy row was rewritten.';
      case 'dead':
        return 'Repair stopped after bounded retries. Retry it, or abandon this frozen run and start a fresh repair.';
    }
  }
</script>

<article class="settings-card capture-date-candidate-backfill-card" aria-labelledby={`capture-date-candidate-backfill-${membership.library_id}`}>
  <header class="capture-date-candidate-backfill-heading">
    <div>
      <span class="eyebrow">Capture evidence maintenance</span>
      <h2 id={`capture-date-candidate-backfill-${membership.library_id}`}>{membership.library_name}</h2>
    </div>
  </header>

  <p class="settings-note capture-date-candidate-backfill-intro">
    This bounded repair fills missing historical filename and source-modified evidence from already stored, normalized revision witnesses. It never changes EXIF, legacy dates, timezone policy, or user corrections; a missing source-modified witness is never invented, and timezone-policy rebuild remains separate.
  </p>

  {#if loading}
    <p class="settings-note" role="status" aria-live="polite">Loading capture-date evidence status…</p>
  {:else}
    <p class="capture-date-candidate-backfill-current" role="status" aria-live="polite">{runStatusLabel(run)}</p>
  {/if}

  {#if message}<p class="form-message success" role="status">{message}</p>{/if}
  {#if errorMessage}
    <div class="capture-date-candidate-backfill-error">
      <p class="form-message error" role="alert">{errorMessage}</p>
      <button class="capture-date-candidate-backfill-secondary" type="button" onclick={() => void loadStatus()} disabled={isBusy}>
        Reload evidence status
      </button>
    </div>
  {/if}

  {#if run}
    <section class="capture-date-candidate-backfill-progress" aria-label="Capture-date candidate repair progress" aria-live="polite">
      <div class="capture-date-candidate-backfill-progress-heading">
        <div>
          <span class="eyebrow">{run.status === 'freezing' ? 'Freeze phase' : run.status === 'publishing' ? 'Publish phase' : 'Repair run'}</span>
          <strong>{runStatusLabel(run)}</strong>
        </div>
        <span class="capture-date-candidate-backfill-state">{run.status}</span>
      </div>
      <dl class="capture-date-candidate-backfill-counts">
        <div><dt>{run.status === 'freezing' ? 'Examined so far' : 'Examined'}</dt><dd>{run.examined}</dd></div>
        <div><dt>{run.status === 'freezing' ? 'Frozen eligible' : 'Eligible'}</dt><dd>{run.eligible}</dd></div>
        <div><dt>Processed</dt><dd>{run.processed}</dd></div>
        <div><dt>Changed</dt><dd>{run.changed}</dd></div>
        <div><dt>Unchanged</dt><dd>{run.unchanged}</dd></div>
        <div><dt>Stale</dt><dd>{run.stale}</dd></div>
        <div><dt>Filename facts</dt><dd>{run.filename_appended}</dd></div>
        <div><dt>Source-time facts</dt><dd>{run.source_appended}</dd></div>
      </dl>
      {#if run.status === 'freezing'}
        <p class="capture-date-candidate-backfill-freeze-note">The scan is bounded and resumable. Examined is the number seen so far; the frozen eligible count is not yet a final library total.</p>
      {/if}
      {#if run.status === 'queued' || run.status === 'freezing' || run.status === 'publishing' || run.status === 'cancelling'}
        <button class="capture-date-candidate-backfill-secondary" type="button" onclick={() => void action('cancel')} disabled={!canCancel}>
          {actionPending === 'cancel' ? 'Cancelling…' : run.status === 'cancelling' ? 'Cancellation requested' : 'Cancel repair'}
        </button>
      {:else if run.status === 'dead'}
        <div class="capture-date-candidate-backfill-dead-actions">
          <button class="capture-date-candidate-backfill-primary" type="button" onclick={() => void action('retry')} disabled={!canRetry}>
            {actionPending === 'retry' ? 'Retrying…' : 'Retry repair'}
          </button>
          <button class="capture-date-candidate-backfill-secondary" type="button" onclick={() => void action('cancel')} disabled={!canCancel}>
            {actionPending === 'cancel' ? 'Cancelling…' : 'Abandon this run'}
          </button>
        </div>
      {/if}
    </section>
  {/if}

  {#if canStart}
    <button class="capture-date-candidate-backfill-primary" type="button" onclick={() => void action('start')} disabled={isBusy}>
      {actionPending === 'start' ? 'Starting repair…' : run?.status === 'completed' || run?.status === 'cancelled' ? 'Run repair again' : 'Start historical repair'}
    </button>
  {/if}
</article>

<style>
  .capture-date-candidate-backfill-card,
  .capture-date-candidate-backfill-progress,
  .capture-date-candidate-backfill-error,
  .capture-date-candidate-backfill-dead-actions {
    display: grid;
    gap: 14px;
  }

  .capture-date-candidate-backfill-heading {
    display: flex;
    align-items: start;
    justify-content: space-between;
    gap: 14px;
  }

  .capture-date-candidate-backfill-heading h2 {
    margin-bottom: 0;
  }

  .capture-date-candidate-backfill-intro,
  .capture-date-candidate-backfill-current {
    margin-top: 0;
  }

  .capture-date-candidate-backfill-current {
    color: var(--ink-soft);
    font-size: 11px;
    line-height: 1.5;
  }

  .capture-date-candidate-backfill-progress {
    padding: 14px;
    border: 1px solid var(--line);
    border-radius: 11px;
    background: color-mix(in srgb, var(--paper) 48%, transparent);
  }

  .capture-date-candidate-backfill-progress-heading {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }

  .capture-date-candidate-backfill-progress-heading > div {
    display: grid;
    gap: 4px;
  }

  .capture-date-candidate-backfill-progress-heading > div > strong {
    font-size: 12px;
  }

  .capture-date-candidate-backfill-state {
    padding: 5px 8px;
    border-radius: 999px;
    color: var(--purple-deep);
    background: var(--purple-soft);
    font-size: 8px;
    font-weight: 800;
    letter-spacing: 0.04em;
    text-transform: uppercase;
  }

  .capture-date-candidate-backfill-counts {
    display: grid;
    grid-template-columns: repeat(4, minmax(0, 1fr));
    gap: 8px;
    margin: 0;
  }

  .capture-date-candidate-backfill-counts > div {
    display: grid;
    gap: 3px;
    min-width: 0;
    padding: 8px;
    border: 1px solid var(--line);
    border-radius: 8px;
    background: color-mix(in srgb, var(--paper) 78%, transparent);
  }

  .capture-date-candidate-backfill-counts dt {
    color: var(--ink-faint);
    font-size: 8px;
    font-weight: 700;
    text-transform: uppercase;
  }

  .capture-date-candidate-backfill-counts dd {
    margin: 0;
    color: var(--ink);
    font-size: 12px;
    font-weight: 800;
  }

  .capture-date-candidate-backfill-freeze-note {
    margin: 0;
    color: var(--ink-soft);
    font-size: 11px;
    line-height: 1.5;
  }

  .capture-date-candidate-backfill-primary,
  .capture-date-candidate-backfill-secondary {
    width: fit-content;
    min-height: 40px;
    padding: 0 14px;
    border: 1px solid #51365c;
    border-radius: 9px;
    color: #fffafc;
    background: #51365c;
    cursor: pointer;
    font-size: 11px;
    font-weight: 750;
  }

  .capture-date-candidate-backfill-primary:focus-visible,
  .capture-date-candidate-backfill-secondary:focus-visible {
    outline: 2px solid #e2c8e7;
    outline-offset: 3px;
    box-shadow: 0 0 0 2px #51365c;
  }

  .capture-date-candidate-backfill-primary:disabled,
  .capture-date-candidate-backfill-secondary:disabled {
    cursor: not-allowed;
    border-color: #442c4f;
    color: #f7eff9;
    background: #442c4f;
    opacity: 1;
  }

  @media (max-width: 620px) {
    .capture-date-candidate-backfill-heading,
    .capture-date-candidate-backfill-progress-heading {
      align-items: flex-start;
      flex-direction: column;
    }

    .capture-date-candidate-backfill-counts {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }
  }
</style>
