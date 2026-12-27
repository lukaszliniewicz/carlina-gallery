<script lang="ts">
  import { onDestroy, onMount, tick } from 'svelte';
  import { APIError, type AuthenticatedSession } from './auth';
  import {
    activateNextcloudOrigin,
    cancelNextcloudOriginValidation,
    getNextcloudOriginSettings,
    newNextcloudOriginIdempotencyKey,
    pauseNextcloudOrigin,
    pollNextcloudOriginValidation,
    retireNextcloudOrigin,
    resumeNextcloudOrigin,
    stageNextcloudOrigin,
    startNextcloudOriginValidation,
    type NextcloudOrigin,
    type NextcloudOriginAuthority,
    type NextcloudOriginLifecycleInput,
    type NextcloudOriginNetworkPolicy,
    type NextcloudOriginSettings,
    type NextcloudOriginValidationStart
  } from './nextcloud-origin-settings';

  let {
    auth,
    nextcloudOriginSettingsEnabled
  }: { auth: AuthenticatedSession; nextcloudOriginSettingsEnabled: boolean } = $props();

  let settings = $state<NextcloudOriginSettings | null>(null);
  let loading = $state(false);
  let actionPending = $state('');
  let errorMessage = $state('');
  let statusMessage = $state('');
  let canonicalOrigin = $state('');
  let networkPolicy = $state<NextcloudOriginNetworkPolicy>('public');
  let privateLANAcknowledged = $state(false);
  let validationMessage = $state('');
  let loginURL = $state('');
  let validationRunning = $state(false);
  let validationOriginID = '';
  let validationAttemptID = '';
  let validationBrowserSecret = '';
  let validationController: AbortController | null = null;
  let statusController: AbortController | null = null;
  let validationRun = 0;
  let popup: Window | null = null;
  let stageOriginInput = $state<HTMLInputElement>();
  let pageHeading = $state<HTMLElement>();
  let previousActionOrigin: HTMLElement | null = null;
  let retirementOriginID = $state('');
  let identityScope = '';

  const isAdministrator = $derived(
    auth.user.system_role === 'admin' && nextcloudOriginSettingsEnabled
  );
  const commandLocked = $derived(Boolean(loading || actionPending || validationRunning));
  const stageIssue = $derived.by(() => {
    const origin = canonicalOrigin.trim();
    if (!origin) return 'Enter a Nextcloud server URL.';
    try {
      const parsed = new URL(origin);
      if (parsed.protocol !== 'https:') return 'Use an HTTPS Nextcloud server URL.';
      if (parsed.username || parsed.password || parsed.search || parsed.hash || parsed.pathname !== '/') {
        return 'Enter only the Nextcloud server origin, without a path, query, or credentials.';
      }
    } catch {
      return 'Enter a valid HTTPS Nextcloud server URL.';
    }
    if (networkPolicy === 'private_lan' && !privateLANAcknowledged) {
      return 'Acknowledge the private-LAN warning before staging this server.';
    }
    return '';
  });

  $effect(() => {
    const nextIdentityScope = `${auth.session.id}\u0000${auth.user.id}`;
    if (!identityScope) {
      identityScope = nextIdentityScope;
    } else if (nextIdentityScope !== identityScope) {
      identityScope = nextIdentityScope;
      abortValidation(false);
      statusController?.abort();
      statusController = null;
      loading = false;
      settings = null;
      errorMessage = '';
      statusMessage = '';
      validationMessage = '';
      retirementOriginID = '';
      if (isAdministrator) void refresh();
      return;
    }
    if (!isAdministrator) {
      abortValidation(false);
      statusController?.abort();
      statusController = null;
      loading = false;
      settings = null;
      errorMessage = '';
      statusMessage = '';
      retirementOriginID = '';
    }
  });

  onMount(() => {
    if (isAdministrator) void refresh();
  });

  onDestroy(() => {
    abortValidation(true);
    statusController?.abort();
    statusController = null;
    validationRun += 1;
    closePopup();
  });

  async function refresh(focusHeading = false) {
    if (!isAdministrator || loading) return;
    const controller = new AbortController();
    statusController?.abort();
    statusController = controller;
    loading = true;
    errorMessage = '';
    try {
      settings = await getNextcloudOriginSettings(fetch, controller.signal);
      if (focusHeading) await focusElement(pageHeading);
    } catch (error) {
      if (controller.signal.aborted) return;
      errorMessage = messageFor(error, 'Nextcloud server settings could not be loaded.');
      await focusID('nextcloud-origin-error');
    } finally {
      if (statusController === controller) {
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
        await focusElement(stageOriginInput);
      }
      return;
    }
    const expectedAuthority = copyAuthority(settings.authority);
    const input = {
      expected_authority: expectedAuthority,
      canonical_origin: canonicalOrigin.trim(),
      network_policy: networkPolicy
    };
    actionPending = 'stage';
    errorMessage = '';
    statusMessage = '';
    const origin = canonicalOrigin.trim();
    try {
      settings = await stageNextcloudOrigin(input, auth.csrf_token, {
        idempotencyKey: newNextcloudOriginIdempotencyKey()
      });
      canonicalOrigin = '';
      privateLANAcknowledged = false;
      networkPolicy = 'public';
      statusMessage = `${origin} is staged. Validate it before activating it.`;
      await focusID('nextcloud-origin-status');
    } catch (error) {
      await handleMutationError(error, 'The Nextcloud server could not be staged.');
    } finally {
      actionPending = '';
    }
  }

  async function transition(origin: NextcloudOrigin, action: 'pause' | 'resume') {
    if (!settings || commandLocked) return;
    previousActionOrigin = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    actionPending = `${action}-${origin.origin_revision_id}`;
    errorMessage = '';
    statusMessage = '';
    const input: NextcloudOriginLifecycleInput = {
      expected_authority: copyAuthority(settings.authority),
      expected_lifecycle_generation: origin.lifecycle_generation,
      expected_lifecycle_state: origin.state
    };
    try {
      settings = action === 'pause'
        ? await pauseNextcloudOrigin(origin.origin_revision_id, input, auth.csrf_token, {
            idempotencyKey: newNextcloudOriginIdempotencyKey()
          })
        : await resumeNextcloudOrigin(origin.origin_revision_id, input, auth.csrf_token, {
            idempotencyKey: newNextcloudOriginIdempotencyKey()
          });
      statusMessage = `${origin.canonical_origin} is now ${action === 'pause' ? 'paused' : 'staged for use'}.`;
      await restoreActionFocus();
    } catch (error) {
      await handleMutationError(error, `The server could not be ${action}d.`);
    } finally {
      actionPending = '';
    }
  }

  async function beginValidation(origin: NextcloudOrigin) {
    if (!settings || commandLocked || origin.state !== 'staged') return;
    previousActionOrigin = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const currentRun = ++validationRun;
    const controller = new AbortController();
    validationController = controller;
    validationRunning = true;
    validationOriginID = origin.origin_revision_id;
    validationAttemptID = '';
    validationBrowserSecret = '';
    loginURL = '';
    validationMessage = 'Opening a secure Nextcloud validation window…';
    errorMessage = '';
    popup = openWaitingWindow();
    try {
      const started = await startNextcloudOriginValidation(
        origin.origin_revision_id,
        copyAuthority(settings.authority),
        auth.csrf_token,
        { signal: controller.signal }
      );
      if (currentRun !== validationRun || controller.signal.aborted) return;
      if (started.state !== 'issued') {
        closePopup();
        validationMessage = 'An existing validation attempt is already in progress or has finished. Let it finish or expire before trying again.';
        return;
      }
      validationAttemptID = started.attempt_id;
      validationBrowserSecret = started.browser_secret;
      loginURL = started.login_url;
      if (popup && !popup.closed) popup.location.replace(started.login_url);
      validationMessage = popup
        ? 'Finish authorizing Carlina in the Nextcloud window. This page will continue automatically.'
        : 'The authorization popup was blocked. Open the link below, authorize Carlina, then return here.';
      const result = await waitForValidation(started, currentRun, controller.signal);
      if (!result || currentRun !== validationRun) return;
      if (result.state === 'cancelled') {
        validationMessage = 'Validation was cancelled.';
      } else {
        validationMessage = result.succeeded
          ? 'Nextcloud validation succeeded. The server remains staged until you activate it explicitly.'
          : 'Nextcloud validation failed. The server remains staged and can be validated again.';
      }
      clearValidationSecrets();
      closePopup();
      await refresh();
      await focusID('nextcloud-origin-validation-status');
    } catch (error) {
      if (currentRun !== validationRun || controller.signal.aborted) return;
      validationMessage = messageFor(error, 'Nextcloud validation could not be completed.');
      clearValidationSecrets();
      closePopup();
      await focusID('nextcloud-origin-error');
    } finally {
      if (currentRun === validationRun) {
        validationRunning = false;
        validationController = null;
      }
    }
  }

  async function waitForValidation(
    started: Extract<NextcloudOriginValidationStart, { state: 'issued' }>,
    currentRun: number,
    signal: AbortSignal
  ) {
    const expiresAt = Date.parse(started.expires_at);
    while (currentRun === validationRun && !signal.aborted && Date.now() < expiresAt) {
      await delay(3000, signal);
      if (currentRun !== validationRun || signal.aborted) return null;
      try {
        const result = await pollNextcloudOriginValidation(
          validationOriginID,
          validationAttemptID,
          validationBrowserSecret,
          auth.csrf_token,
          { signal }
        );
        if (result.state !== 'pending') return result;
      } catch (error) {
        if (error instanceof APIError && error.status === 503) {
          validationMessage = 'Nextcloud is temporarily unavailable; Carlina is still waiting safely.';
          continue;
        }
        throw error;
      }
    }
    throw new APIError('The validation window expired.', 410, 'nextcloud_origin_validation_expired');
  }

  async function cancelValidation() {
    const attemptID = validationAttemptID;
    const secret = validationBrowserSecret;
    const originID = validationOriginID;
    const controller = validationController;
    validationRun += 1;
    controller?.abort();
    closePopup();
    clearValidationSecrets();
    validationRunning = false;
    validationMessage = 'Cancelling validation…';
    if (attemptID && secret && originID) {
      try {
        await cancelNextcloudOriginValidation(originID, attemptID, secret, auth.csrf_token);
        validationMessage = 'Validation was cancelled.';
      } catch (error) {
        validationMessage = error instanceof APIError && (error.status === 409 || error.status === 410)
          ? 'The validation attempt was already closed.'
          : 'Carlina stopped polling, but could not confirm cancellation; the attempt will expire automatically.';
      }
    } else {
      validationMessage = 'Validation was cancelled.';
    }
    validationController = null;
    await restoreActionFocus();
  }

  async function activate(origin: NextcloudOrigin) {
    if (!settings || commandLocked || origin.state !== 'staged' || origin.validation_state !== 'validated') return;
    previousActionOrigin = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    actionPending = `activate-${origin.origin_revision_id}`;
    errorMessage = '';
    statusMessage = '';
    try {
      settings = await activateNextcloudOrigin(
        origin.origin_revision_id,
        {
          expected_authority: copyAuthority(settings.authority),
          expected_lifecycle_generation: origin.lifecycle_generation,
          expected_lifecycle_state: 'staged'
        },
        auth.csrf_token,
        { idempotencyKey: newNextcloudOriginIdempotencyKey() }
      );
      statusMessage = `${origin.canonical_origin} is active. Restart the Carlina services, then reload this page to use the new default server.`;
      await restoreActionFocus();
    } catch (error) {
      await handleMutationError(error, 'The Nextcloud server could not be activated.');
    } finally {
      actionPending = '';
    }
  }

  async function beginRetirement(origin: NextcloudOrigin) {
    if (!settings || commandLocked || origin.state === 'retired' || origin.dependencies.blocked || origin.dependencies.current_runtime) return;
    previousActionOrigin = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    retirementOriginID = origin.origin_revision_id;
    await focusID(`nextcloud-origin-retire-confirm-${origin.origin_revision_id}`);
  }

  function cancelRetirement() {
    retirementOriginID = '';
    void restoreActionFocus();
  }

  async function retire(origin: NextcloudOrigin) {
    if (!settings || commandLocked || retirementOriginID !== origin.origin_revision_id || origin.state === 'retired' || origin.dependencies.blocked || origin.dependencies.current_runtime) return;
    actionPending = `retire-${origin.origin_revision_id}`;
    errorMessage = '';
    statusMessage = '';
    try {
      settings = await retireNextcloudOrigin(
        origin.origin_revision_id,
        {
          expected_authority: copyAuthority(settings.authority),
          expected_lifecycle_generation: origin.lifecycle_generation,
          expected_lifecycle_state: origin.state
        },
        auth.csrf_token,
        { idempotencyKey: newNextcloudOriginIdempotencyKey() }
      );
      retirementOriginID = '';
      statusMessage = `${origin.canonical_origin} was retired.`;
      await restoreActionFocus();
    } catch (error) {
      await handleMutationError(error, 'The Nextcloud server could not be retired.');
    } finally {
      actionPending = '';
    }
  }

  async function handleMutationError(error: unknown, fallback: string) {
    errorMessage = messageFor(error, fallback);
    if (error instanceof APIError && error.status === 409) {
      statusMessage = 'The server version changed. Refreshing the current origin state…';
      await refresh();
    }
    await focusID('nextcloud-origin-error');
  }

  function abortValidation(sendCancel: boolean) {
    const attemptID = validationAttemptID;
    const secret = validationBrowserSecret;
    const originID = validationOriginID;
    validationRun += 1;
    validationController?.abort();
    validationController = null;
    closePopup();
    clearValidationSecrets();
    validationRunning = false;
    if (sendCancel && attemptID && secret && originID) {
      void cancelNextcloudOriginValidation(originID, attemptID, secret, auth.csrf_token).catch(() => undefined);
    }
  }

  function clearValidationSecrets() {
    validationAttemptID = '';
    validationBrowserSecret = '';
    validationOriginID = '';
    loginURL = '';
  }

  function openWaitingWindow(): Window | null {
    const opened = window.open('about:blank', '_blank', 'popup,width=720,height=760');
    if (!opened) return null;
    try {
      opened.opener = null;
      opened.document.title = 'Opening Nextcloud…';
      opened.document.body.textContent = 'Carlina is preparing a secure Nextcloud validation request…';
    } catch {
      // The server-pinned URL is assigned after the request completes.
    }
    return opened;
  }

  function closePopup() {
    if (popup && !popup.closed) popup.close();
    popup = null;
  }

  function delay(milliseconds: number, signal: AbortSignal) {
    return new Promise<void>((resolve, reject) => {
      const timeout = window.setTimeout(resolve, milliseconds);
      const abort = () => {
        window.clearTimeout(timeout);
        reject(new DOMException('The validation request was cancelled.', 'AbortError'));
      };
      signal.addEventListener('abort', abort, { once: true });
    });
  }

  function copyAuthority(authority: NextcloudOriginAuthority): NextcloudOriginAuthority {
    return { ...authority };
  }

  async function restoreActionFocus() {
    await tick();
    if (previousActionOrigin?.isConnected) previousActionOrigin.focus();
    else await focusElement(pageHeading);
    previousActionOrigin = null;
  }

  async function focusID(id: string) {
    await tick();
    document.getElementById(id)?.focus();
  }

  async function focusElement(element: HTMLElement | undefined) {
    await tick();
    element?.focus();
  }

  function messageFor(error: unknown, fallback: string): string {
    if (!(error instanceof APIError)) return fallback;
    if (error.status === 401) return 'Your administrator session has expired. Sign in again.';
    if (error.status === 403) return 'This administrator action is no longer permitted.';
    if (error.status === 409) return 'The server version changed. Refresh and try again.';
    if (error.status === 410) return 'That validation attempt is no longer available. Start a new one when ready.';
    if (error.status === 503) return 'Nextcloud origin settings are temporarily unavailable. Try again shortly.';
    return fallback;
  }

  function lifecycleLabel(origin: NextcloudOrigin) {
    if (origin.state === 'active') return 'Active';
    if (origin.state === 'paused') return 'Paused';
    if (origin.state === 'retired') return 'Retired';
    return 'Staged';
  }

  function validationLabel(origin: NextcloudOrigin) {
    if (origin.validation_state === 'validated') return 'Validated';
    if (origin.validation_state === 'validation_failed') return 'Validation failed';
    if (origin.validation_state === 'unvalidated_bootstrap') return 'Imported, not revalidated';
    return 'Not validated';
  }

  function dependencySummary(origin: NextcloudOrigin): string {
    const labels: string[] = [];
    const dependencies = origin.dependencies;
    if (dependencies.linked_identity) labels.push('linked account');
    if (dependencies.live_connector) labels.push('live connector');
    if (dependencies.active_source) labels.push('active source');
    if (dependencies.active_source_work) labels.push('source work');
    if (dependencies.pending_upload) labels.push('upload');
    if (dependencies.pending_mutation) labels.push('mutation');
    if (dependencies.active_validation) labels.push('validation');
    if (dependencies.open_validation_outcome) labels.push('validation outcome');
    if (dependencies.pending_cleanup) labels.push('cleanup');
    if (dependencies.pending_login_flow) labels.push('sign-in');
    if (dependencies.current_runtime) labels.push('current runtime');
    return labels.join(', ');
  }

</script>

{#if !isAdministrator}
  <section class="nextcloud-origin-settings" aria-labelledby="nextcloud-origin-forbidden-title">
    <h1 id="nextcloud-origin-forbidden-title">Nextcloud servers</h1>
    <p class="form-message error" role="alert">Nextcloud server settings are available only to administrators.</p>
  </section>
{:else}
  <section class="nextcloud-origin-settings" aria-labelledby="nextcloud-origin-title">
    <header class="settings-heading nextcloud-origin-heading">
      <div>
        <h1 id="nextcloud-origin-title" bind:this={pageHeading} tabindex="-1">Nextcloud servers</h1>
        <p>Stage and validate server origins before making one active for Carlina.</p>
      </div>
      <button class="secondary-action" type="button" onclick={() => void refresh()} disabled={commandLocked}>
        {loading ? 'Refreshing…' : 'Refresh'}
      </button>
    </header>

    {#if errorMessage}
      <p id="nextcloud-origin-error" class="form-message error" role="alert" tabindex="-1">{errorMessage}</p>
    {/if}
    {#if statusMessage}
      <p id="nextcloud-origin-status" class="form-message success" role="status" aria-live="polite" tabindex="-1">{statusMessage}</p>
    {/if}
    {#if validationMessage}
      <p id="nextcloud-origin-validation-status" class="form-message" role="status" aria-live="polite" tabindex="-1">{validationMessage}</p>
    {/if}

    <section class="settings-card nextcloud-origin-card" aria-labelledby="nextcloud-origin-current-title">
      <h2 id="nextcloud-origin-current-title">Current servers</h2>
      {#if loading && !settings}
        <p class="settings-note" role="status">Loading server settings…</p>
      {:else if settings?.origins.length}
        <ul class="nextcloud-origin-list">
          {#each settings.origins as origin (origin.origin_revision_id)}
            <li class="nextcloud-origin-row">
              <div class="nextcloud-origin-summary">
                <strong>{origin.canonical_origin}</strong>
                {#if origin.dependencies.current_runtime}
                  <span class="nextcloud-origin-current">Current/default runtime</span>
                {/if}
                <span>{lifecycleLabel(origin)} · {validationLabel(origin)} · {origin.network_policy === 'private_lan' ? 'Private LAN' : 'Public network'}</span>
                <small>Lifecycle generation {origin.lifecycle_generation}</small>
                {#if origin.state !== 'retired' && origin.dependencies.current_runtime}
                  <small class="nextcloud-origin-blocker">The current/default runtime cannot be retired.</small>
                {:else if origin.state !== 'retired' && origin.dependencies.blocked}
                  <small id={`nextcloud-origin-retire-blocked-${origin.origin_revision_id}`} class="nextcloud-origin-blocker">
                    Retirement blocked by {dependencySummary(origin) || 'the current dependency state'}. Resolve dependencies in Account.
                  </small>
                {/if}
              </div>
              <div class="nextcloud-origin-actions">
                {#if origin.state === 'active'}
                  <button class="secondary-action" type="button" onclick={() => void transition(origin, 'pause')} disabled={commandLocked}>Pause</button>
                {:else if origin.state === 'paused'}
                  <button class="secondary-action" type="button" onclick={() => void transition(origin, 'resume')} disabled={commandLocked}>Resume</button>
                {/if}
                {#if origin.state === 'staged' && origin.validation_state !== 'validated'}
                  <button class="secondary-action" type="button" onclick={() => void beginValidation(origin)} disabled={commandLocked}>Validate</button>
                {/if}
                {#if origin.state === 'staged' && origin.validation_state === 'validated'}
                  <button class="primary-action" type="button" onclick={() => void activate(origin)} disabled={commandLocked}>Activate</button>
                {/if}
                {#if origin.state !== 'retired' && !origin.dependencies.current_runtime}
                  {#if retirementOriginID === origin.origin_revision_id}
                    <div class="nextcloud-origin-retire-confirm" role="group" aria-labelledby={`nextcloud-origin-retire-label-${origin.origin_revision_id}`}>
                      <p id={`nextcloud-origin-retire-label-${origin.origin_revision_id}`}>Retire {origin.canonical_origin}?</p>
                      <button
                        id={`nextcloud-origin-retire-confirm-${origin.origin_revision_id}`}
                        class="primary-action"
                        type="button"
                        onclick={() => void retire(origin)}
                        disabled={commandLocked || origin.dependencies.blocked}
                      >
                        {actionPending === `retire-${origin.origin_revision_id}` ? 'Retiring…' : 'Confirm retire'}
                      </button>
                      <button class="quiet-action" type="button" onclick={cancelRetirement} disabled={commandLocked}>Cancel</button>
                    </div>
                  {:else}
                    <button
                      class="quiet-action"
                      type="button"
                      onclick={() => void beginRetirement(origin)}
                      disabled={commandLocked || origin.dependencies.blocked}
                      aria-describedby={origin.dependencies.blocked ? `nextcloud-origin-retire-blocked-${origin.origin_revision_id}` : undefined}
                    >
                      Retire
                    </button>
                  {/if}
                {:else if origin.state !== 'retired' && origin.dependencies.current_runtime}
                  <small class="nextcloud-origin-current-note">Current/default runtime</small>
                {/if}
              </div>
            </li>
          {/each}
        </ul>
      {:else if settings}
        <p class="settings-note">No Nextcloud servers have been staged yet.</p>
      {/if}
    </section>

    <section class="settings-card nextcloud-origin-card" aria-labelledby="nextcloud-origin-stage-title">
      <h2 id="nextcloud-origin-stage-title">Stage a server</h2>
      <p class="settings-note">Staging records a new immutable origin. It does not replace, activate, or edit an existing server.</p>
      <form class="nextcloud-origin-form" onsubmit={stage}>
        <label for="nextcloud-origin-url">Nextcloud server URL</label>
        <input
          bind:this={stageOriginInput}
          id="nextcloud-origin-url"
          name="canonical-origin"
          type="url"
          placeholder="https://cloud.example.test"
          autocomplete="url"
          spellcheck="false"
          bind:value={canonicalOrigin}
          disabled={commandLocked}
          required
        />
        <fieldset disabled={commandLocked}>
          <legend>Network policy</legend>
          <label class="nextcloud-origin-choice">
            <input type="radio" name="network-policy" value="public" bind:group={networkPolicy} />
            <span><strong>Public network</strong><small>Use the normal HTTPS network path.</small></span>
          </label>
          <label class="nextcloud-origin-choice">
            <input type="radio" name="network-policy" value="private_lan" bind:group={networkPolicy} />
            <span><strong>Private LAN</strong><small>Use only when this server is reachable on your trusted private network.</small></span>
          </label>
          {#if networkPolicy === 'private_lan'}
            <label class="nextcloud-origin-acknowledgement">
              <input type="checkbox" bind:checked={privateLANAcknowledged} />
              <span>I understand that private-LAN access is only appropriate for a network I control.</span>
            </label>
          {/if}
        </fieldset>
        <div class="nextcloud-origin-form-actions">
          <button class="primary-action" type="submit" disabled={commandLocked || Boolean(stageIssue)}>
            {actionPending === 'stage' ? 'Staging…' : 'Stage server'}
          </button>
          {#if stageIssue}<small class="settings-note">{stageIssue}</small>{/if}
        </div>
      </form>
    </section>

    {#if validationRunning}
      <div class="nextcloud-origin-validation-actions">
        <button class="quiet-action" type="button" onclick={() => void cancelValidation()}>Cancel validation</button>
        {#if loginURL}<a href={loginURL} target="_blank" rel="noreferrer">Open the Nextcloud authorization window</a>{/if}
      </div>
    {/if}

    {#if settings}
      <p class="settings-note nextcloud-origin-authority">Current authority generation {settings.authority.generation}.</p>
    {/if}
  </section>
{/if}

<style>
  .nextcloud-origin-settings { display: grid; gap: 18px; min-width: 0; }
  .nextcloud-origin-heading { align-items: flex-start; }
  .nextcloud-origin-heading h1 { margin: 0; }
  .nextcloud-origin-heading p { margin: 6px 0 0; color: var(--ink-soft); font-size: 11px; line-height: 1.45; }
  .nextcloud-origin-card { display: grid; gap: 13px; }
  .nextcloud-origin-card h2 { margin: 0; font-size: 20px; }
  .nextcloud-origin-list { display: grid; gap: 9px; margin: 0; padding: 0; list-style: none; }
  .nextcloud-origin-row { display: flex; align-items: flex-start; justify-content: space-between; gap: 16px; padding: 13px 0; border-top: 1px solid var(--line); }
  .nextcloud-origin-row:first-child { border-top: 0; padding-top: 0; }
  .nextcloud-origin-summary { display: grid; gap: 4px; min-width: 0; }
  .nextcloud-origin-summary strong { overflow-wrap: anywhere; font-size: 13px; }
  .nextcloud-origin-summary span, .nextcloud-origin-summary small { color: var(--ink-soft); font-size: 10px; line-height: 1.35; }
  .nextcloud-origin-summary small { color: var(--ink-faint); }
  .nextcloud-origin-current, .nextcloud-origin-current-note { color: var(--purple-deep) !important; font-weight: 700; }
  .nextcloud-origin-blocker { max-width: 620px; color: var(--ink-soft) !important; }
  .nextcloud-origin-actions, .nextcloud-origin-form-actions, .nextcloud-origin-validation-actions { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; }
  .nextcloud-origin-actions { justify-content: flex-end; }
  .nextcloud-origin-retire-confirm { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; padding: 8px; border: 1px solid var(--line); border-radius: 7px; }
  .nextcloud-origin-retire-confirm p { margin: 0; color: var(--ink-soft); font-size: 10px; }
  .nextcloud-origin-form { display: grid; gap: 9px; max-width: 650px; }
  .nextcloud-origin-form > label, .nextcloud-origin-form legend { color: var(--ink-soft); font-size: 10px; font-weight: 700; }
  .nextcloud-origin-form input[type='url'] { width: 100%; min-height: 39px; padding: 9px 11px; border: 1px solid var(--line); border-radius: 7px; color: var(--ink); background: transparent; font: inherit; }
  .nextcloud-origin-form fieldset { display: grid; gap: 8px; margin: 4px 0 0; padding: 0; border: 0; }
  .nextcloud-origin-choice, .nextcloud-origin-acknowledgement { display: flex; align-items: flex-start; gap: 8px; color: var(--ink-soft); font-size: 10px; line-height: 1.4; }
  .nextcloud-origin-choice span { display: grid; gap: 2px; }
  .nextcloud-origin-choice small { color: var(--ink-faint); }
  .nextcloud-origin-acknowledgement { margin-top: 2px; color: var(--ink); }
  .nextcloud-origin-form-actions { margin-top: 4px; }
  .nextcloud-origin-validation-actions { justify-content: flex-start; }
  .nextcloud-origin-validation-actions a { color: var(--purple-deep); font-size: 10px; font-weight: 700; }
  .nextcloud-origin-authority { margin: 0; }
  @media (max-width: 600px) {
    .nextcloud-origin-row { display: grid; gap: 10px; }
    .nextcloud-origin-actions { justify-content: flex-start; }
    .nextcloud-origin-actions button { flex: 1 1 110px; }
  }
</style>
