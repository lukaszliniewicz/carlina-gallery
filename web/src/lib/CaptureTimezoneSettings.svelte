<script lang="ts">
  import { onMount } from 'svelte';

  import type { Membership } from './auth';
  import {
    cancelCaptureTimezone,
    captureTimezoneErrorMessage,
    getCaptureTimezoneOptions,
    getCaptureTimezoneStatus,
    retryCaptureTimezone,
    updateCaptureTimezone,
    type CaptureTimezoneOptions,
    type CaptureTimezoneStatus
  } from './capture-timezone';

  const unknownTimezone = '__carlina_leave_unresolved__';
  const pollIntervalMs = 2000;
  const maximumPollRetryAttempts = 3;
  const maximumPollRetryDelayMs = 16000;

  let {
    membership,
    csrfToken
  }: { membership: Membership; csrfToken: string } = $props();

  let options = $state<CaptureTimezoneOptions | null>(null);
  let status = $state<CaptureTimezoneStatus | null>(null);
  let selectedTimezone = $state('');
  let selectionDirty = $state(false);
  let loading = $state(false);
  let actionPending = $state<'save' | 'cancel' | 'retry' | 'rebuild' | ''>('');
  let message = $state('');
  let errorMessage = $state('');
  let disposed = false;
  let requestGeneration = 0;
  let pollTimer: ReturnType<typeof setTimeout> | undefined;
  let pollRetryAttempts = 0;

  const pending = $derived(status?.pending);
  const progress = $derived(status?.progress);
  const active = $derived(status?.active);
  const hasPending = $derived(Boolean(pending));
  const isBusy = $derived(loading || actionPending !== '');
  const selectedValue = $derived(selectedTimezone === unknownTimezone ? null : selectedTimezone || undefined);
  const browserSuggestion = $derived.by(() => {
    if (!options || typeof Intl === 'undefined') return '';
    const suggested = Intl.DateTimeFormat().resolvedOptions().timeZone;
    return options.timezones.includes(suggested) ? suggested : '';
  });
  const activeDescription = $derived.by(() => {
    if (!status) return '';
    if (!active) return 'No capture timezone policy is active. Camera wall times remain unresolved.';
    if (active.timezone === null) return 'Camera time is explicitly left unresolved for this library.';
    return `Camera wall times are being interpreted as ${active.timezone}.`;
  });
  const selectedMatchesActive = $derived(
    Boolean(active && (active.timezone === null ? selectedTimezone === unknownTimezone : selectedTimezone === active.timezone))
  );
  const canSave = $derived(
    Boolean(status && selectedValue !== undefined && !hasPending && !isBusy && !selectedMatchesActive)
  );
  const canRebuild = $derived(
    Boolean(active?.timezone && active.rebuild_required && !hasPending && !isBusy)
  );
  const canCancel = $derived(
    Boolean(pending && progress && (progress.status === 'queued' || progress.status === 'running') && !isBusy)
  );
  const canRetry = $derived(Boolean(pending && progress?.status === 'dead' && !isBusy));
  const canCancelDead = $derived(Boolean(pending && progress?.status === 'dead' && !isBusy));

  onMount(() => {
    disposed = false;
    void loadSettings(true);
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

  function synchronizeSelection(nextStatus: CaptureTimezoneStatus, force: boolean) {
    if (selectionDirty && !force) return;
    if (!nextStatus.active) selectedTimezone = '';
    else selectedTimezone = nextStatus.active.timezone ?? unknownTimezone;
    selectionDirty = false;
  }

  function applyStatus(nextStatus: CaptureTimezoneStatus, forceSelection = false) {
    status = nextStatus;
    synchronizeSelection(nextStatus, forceSelection);
    schedulePoll(nextStatus);
  }

  function schedulePoll(nextStatus: CaptureTimezoneStatus) {
    stopPolling();
    pollRetryAttempts = 0;
    if (!canPoll(nextStatus)) return;
    const generation = requestGeneration;
    pollTimer = setTimeout(() => void refreshStatus(generation), pollIntervalMs);
  }

  function canPoll(nextStatus: CaptureTimezoneStatus | null) {
    return Boolean(
      nextStatus?.pending &&
        nextStatus.progress &&
        !actionPending &&
        !disposed &&
        (nextStatus.progress.status === 'queued' || nextStatus.progress.status === 'running')
    );
  }

  function schedulePollRetry(generation: number) {
    stopPolling();
    if (!requestIsCurrent(generation) || !canPoll(status) || pollRetryAttempts >= maximumPollRetryAttempts) return;
    pollRetryAttempts += 1;
    const delay = Math.min(pollIntervalMs * 2 ** pollRetryAttempts, maximumPollRetryDelayMs);
    pollTimer = setTimeout(() => void refreshStatus(generation), delay);
  }

  async function loadSettings(forceSelection: boolean) {
    const generation = beginRequest();
    loading = true;
    errorMessage = '';
    try {
      const [nextStatus, nextOptions] = await Promise.all([
        getCaptureTimezoneStatus(membership.library_id),
        getCaptureTimezoneOptions(membership.library_id)
      ]);
      if (!requestIsCurrent(generation)) return;
      options = nextOptions;
      applyStatus(nextStatus, forceSelection);
      errorMessage = '';
    } catch (error) {
      if (!requestIsCurrent(generation)) return;
      errorMessage = captureTimezoneErrorMessage(error);
      schedulePollRetry(generation);
    } finally {
      if (requestIsCurrent(generation)) loading = false;
    }
  }

  async function refreshStatus(scheduledGeneration: number) {
    if (!requestIsCurrent(scheduledGeneration) || actionPending) return;
    const generation = beginRequest();
    try {
      const nextStatus = await getCaptureTimezoneStatus(membership.library_id);
      if (!requestIsCurrent(generation)) return;
      applyStatus(nextStatus);
      errorMessage = '';
    } catch (error) {
      if (!requestIsCurrent(generation)) return;
      errorMessage = captureTimezoneErrorMessage(error);
      schedulePollRetry(generation);
    }
  }

  function chooseTimezone(event: Event) {
    if (isBusy || hasPending) return;
    selectedTimezone = (event.currentTarget as HTMLSelectElement).value;
    selectionDirty = true;
    errorMessage = '';
    message = '';
  }

  function useSuggestion() {
    if (!browserSuggestion || isBusy || hasPending) return;
    selectedTimezone = browserSuggestion;
    selectionDirty = true;
    message = 'Browser timezone selected. Save it to create the library policy.';
    errorMessage = '';
  }

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (!status || !canSave) return;
    await update(selectedValue, 'save');
  }

  async function rebuild() {
    if (!active?.timezone || !canRebuild) return;
    selectedTimezone = active.timezone;
    selectionDirty = true;
    await update(active.timezone, 'rebuild');
  }

  async function update(timezone: string | null | undefined, action: 'save' | 'rebuild') {
    if (!status || timezone === undefined || actionPending || hasPending) return;
    const generation = beginRequest();
    actionPending = action;
    errorMessage = '';
    message = '';
    try {
      const nextStatus = await updateCaptureTimezone(
        membership.library_id,
        timezone,
        status.generation,
        csrfToken
      );
      if (!requestIsCurrent(generation)) return;
      applyStatus(nextStatus, true);
      message =
        timezone === null
          ? 'Camera time is now explicitly left unresolved for this library.'
          : 'Capture timezone processing was scheduled. The current policy stays active until it completes.';
    } catch (error) {
      if (!requestIsCurrent(generation)) return;
      errorMessage = captureTimezoneErrorMessage(error, 'save');
      if (isConflict(error)) {
        actionPending = '';
        await loadSettings(true);
        if (!disposed) message = 'The current server policy was reloaded.';
      }
    } finally {
      if (requestIsCurrent(generation)) {
        actionPending = '';
        if (status) schedulePoll(status);
      }
    }
  }

  async function control(action: 'cancel' | 'retry') {
    if (!status || actionPending) return;
    const generation = beginRequest();
    actionPending = action;
    errorMessage = '';
    message = '';
    try {
      const nextStatus =
        action === 'cancel'
          ? await cancelCaptureTimezone(membership.library_id, csrfToken)
          : await retryCaptureTimezone(membership.library_id, csrfToken);
      if (!requestIsCurrent(generation)) return;
      applyStatus(nextStatus, true);
      message = action === 'cancel' ? 'Cancellation was requested for this policy run.' : 'The policy run was queued again.';
    } catch (error) {
      if (!requestIsCurrent(generation)) return;
      errorMessage = captureTimezoneErrorMessage(error, action);
      if (isConflict(error)) {
        actionPending = '';
        await loadSettings(true);
        if (!disposed) message = 'The current server policy was reloaded.';
      }
    } finally {
      if (requestIsCurrent(generation)) {
        actionPending = '';
        if (status) schedulePoll(status);
      }
    }
  }

  function isConflict(error: unknown) {
    return error instanceof Error && 'status' in error && (error as { status?: unknown }).status === 409;
  }
</script>

<article class="settings-card capture-timezone-card" aria-labelledby={`capture-timezone-${membership.library_id}`}>
  <header class="capture-timezone-heading">
    <div>
      <span class="eyebrow">Capture time</span>
      <h2 id={`capture-timezone-${membership.library_id}`}>{membership.library_name}</h2>
    </div>
    {#if options}<small>Tzdata {options.tzdata_version}</small>{/if}
  </header>

  <p class="settings-note capture-timezone-intro">
    Interpret camera timestamps that contain a local date and time but no timezone. Exact-offset timestamps are never changed.
  </p>

  {#if loading}
    <p class="settings-note" aria-live="polite">Loading capture timezone settings…</p>
  {:else}
    <p class="capture-timezone-current" aria-live="polite">{activeDescription}</p>
  {/if}

  {#if message}<p class="form-message success" role="status">{message}</p>{/if}
  {#if errorMessage}
    <div class="capture-timezone-error">
      <p class="form-message error" role="alert">{errorMessage}</p>
      <button class="capture-timezone-secondary" type="button" onclick={() => void loadSettings(true)} disabled={isBusy}>
        Reload settings
      </button>
    </div>
  {/if}

  {#if active?.rebuild_required && active.timezone}
    <section class="capture-timezone-warning" aria-label="Timezone rules changed">
      <strong>Timezone rules changed</strong>
      <p>The server’s timezone rules no longer match the active policy. Rebuild {active.timezone} explicitly before relying on new resolutions.</p>
      <button class="capture-timezone-primary" type="button" onclick={rebuild} disabled={!canRebuild}>
        {actionPending === 'rebuild' ? 'Scheduling rebuild…' : `Rebuild ${active.timezone}`}
      </button>
    </section>
  {/if}

  {#if pending && progress}
    <section class="capture-timezone-progress" aria-label="Capture timezone processing" aria-live="polite">
      <div>
        <span class="eyebrow">Pending policy</span>
        <strong>{pending.timezone ?? 'Leave camera time unresolved'}</strong>
      </div>
      <dl>
        <div><dt>Progress</dt><dd>{progress.completed} / {progress.eligible}</dd></div>
        <div><dt>Resolved</dt><dd>{progress.resolved}</dd></div>
        <div><dt>Ambiguous</dt><dd>{progress.ambiguous}</dd></div>
        <div><dt>Nonexistent</dt><dd>{progress.nonexistent}</dd></div>
      </dl>
      {#if progress.status === 'queued' || progress.status === 'running'}
        <p>{progress.status === 'queued' ? 'Queued for processing.' : 'Processing camera wall times.'}</p>
        <button class="capture-timezone-secondary" type="button" onclick={() => void control('cancel')} disabled={!canCancel}>
          {actionPending === 'cancel' ? 'Cancelling…' : 'Cancel processing'}
        </button>
      {:else if progress.status === 'dead'}
        <p>Processing stopped before this policy could become active.</p>
        <div class="capture-timezone-actions">
          <button class="capture-timezone-primary" type="button" onclick={() => void control('retry')} disabled={!canRetry}>
            {actionPending === 'retry' ? 'Retrying…' : 'Retry processing'}
          </button>
          <button class="capture-timezone-secondary" type="button" onclick={() => void control('cancel')} disabled={!canCancelDead}>
            {actionPending === 'cancel' ? 'Cancelling…' : 'Cancel policy'}
          </button>
        </div>
      {:else}
        <p>This policy is no longer active. Reload the current server state before making another change.</p>
      {/if}
    </section>
  {/if}

  <form class="capture-timezone-form" aria-label={`Capture timezone for ${membership.library_name}`} onsubmit={save}>
    <label for={`capture-timezone-select-${membership.library_id}`}>
      <span>Timezone for camera wall time</span>
      <select
        id={`capture-timezone-select-${membership.library_id}`}
        value={selectedTimezone}
        onchange={chooseTimezone}
        disabled={isBusy || hasPending || !options}
      >
        <option value="">Choose a timezone…</option>
        <option value={unknownTimezone}>Leave camera time unresolved</option>
        {#each options?.timezones ?? [] as timezone (timezone)}
          <option value={timezone}>{timezone}</option>
        {/each}
      </select>
    </label>
    {#if browserSuggestion && browserSuggestion !== selectedTimezone}
      <button class="capture-timezone-suggestion" type="button" onclick={useSuggestion} disabled={isBusy || hasPending}>
        Use browser timezone: {browserSuggestion}
      </button>
    {/if}
    <p class="settings-note capture-timezone-help">
      Choosing a timezone creates a background policy run. Daylight-saving gaps and overlaps remain unresolved instead of being guessed.
    </p>
    <button class="capture-timezone-primary" type="submit" disabled={!canSave}>
      {actionPending === 'save' ? 'Saving…' : 'Save capture timezone'}
    </button>
  </form>
</article>

<style>
  .capture-timezone-card,
  .capture-timezone-form,
  .capture-timezone-progress,
  .capture-timezone-warning,
  .capture-timezone-error {
    display: grid;
    gap: 14px;
  }

  .capture-timezone-heading {
    display: flex;
    align-items: start;
    justify-content: space-between;
    gap: 14px;
  }

  .capture-timezone-heading h2 {
    margin-bottom: 0;
  }

  .capture-timezone-heading small {
    color: var(--ink-faint);
    font-size: 10px;
    font-weight: 700;
  }

  .capture-timezone-intro,
  .capture-timezone-help {
    margin-top: 0;
  }

  .capture-timezone-current,
  .capture-timezone-progress p,
  .capture-timezone-warning p {
    margin: 0;
    color: var(--ink-soft);
    font-size: 11px;
    line-height: 1.5;
  }

  .capture-timezone-warning {
    padding: 13px;
    border: 1px solid rgba(162, 110, 56, 0.34);
    border-radius: 10px;
    background: rgba(190, 140, 73, 0.1);
  }

  .capture-timezone-warning strong {
    color: var(--ink);
    font-size: 12px;
  }

  .capture-timezone-progress {
    padding: 14px;
    border: 1px solid var(--line);
    border-radius: 11px;
    background: color-mix(in srgb, var(--paper) 48%, transparent);
  }

  .capture-timezone-progress > div {
    display: grid;
    gap: 4px;
  }

  .capture-timezone-progress > div > strong {
    font-size: 12px;
  }

  .capture-timezone-progress dl {
    display: grid;
    grid-template-columns: repeat(4, minmax(0, 1fr));
    gap: 8px;
    margin: 0;
  }

  .capture-timezone-progress dl > div {
    display: grid;
    gap: 3px;
  }

  .capture-timezone-progress dt {
    color: var(--ink-faint);
    font-size: 9px;
  }

  .capture-timezone-progress dd {
    margin: 0;
    font-size: 11px;
    font-weight: 750;
  }

  .capture-timezone-form label {
    display: grid;
    gap: 7px;
    color: var(--ink-soft);
    font-size: 11px;
    font-weight: 700;
  }

  .capture-timezone-form select {
    width: 100%;
    min-height: 42px;
    padding: 0 11px;
    border: 1px solid var(--line-strong);
    border-radius: 9px;
    color: var(--ink);
    background: color-mix(in srgb, var(--paper) 70%, transparent);
    outline: 0;
  }

  .capture-timezone-form select:focus {
    border-color: var(--purple);
    box-shadow: 0 0 0 3px rgba(112, 80, 125, 0.12);
  }

  .capture-timezone-primary,
  .capture-timezone-secondary,
  .capture-timezone-suggestion {
    min-height: 40px;
    padding: 0 14px;
    border-radius: 9px;
    cursor: pointer;
    font-size: 11px;
    font-weight: 750;
  }

  .capture-timezone-primary {
    width: fit-content;
    border: 1px solid #51365c;
    color: #fffafc;
    background: #51365c;
  }

  .capture-timezone-secondary,
  .capture-timezone-suggestion {
    width: fit-content;
    border: 1px solid #51365c;
    color: #fffafc;
    background: #51365c;
  }

  .capture-timezone-actions {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }

  .capture-timezone-primary:focus-visible,
  .capture-timezone-secondary:focus-visible,
  .capture-timezone-suggestion:focus-visible,
  .capture-timezone-form select:focus-visible {
    outline: 2px solid #e2c8e7;
    outline-offset: 3px;
    box-shadow: 0 0 0 2px #51365c;
  }

  .capture-timezone-primary:disabled,
  .capture-timezone-secondary:disabled,
  .capture-timezone-suggestion:disabled,
  .capture-timezone-form select:disabled {
    cursor: not-allowed;
    border-color: #442c4f;
    color: #f7eff9;
    background: #442c4f;
    opacity: 1;
  }

  @media (max-width: 620px) {
    .capture-timezone-heading {
      align-items: start;
      flex-direction: column;
    }

    .capture-timezone-progress dl {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }
  }
</style>
