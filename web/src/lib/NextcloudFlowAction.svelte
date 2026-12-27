<script lang="ts">
  import { onDestroy } from 'svelte';
  import {
    APIError,
    cancelNextcloudFlow,
    pollNextcloudFlow,
    startNextcloudFlow,
    type NextcloudFlowStart,
    type NextcloudPollResult
  } from './auth';

  type CompletedResult = Exclude<NextcloudPollResult, { state: 'pending' }>;

  let {
    intent,
    csrfToken = '',
    label,
    oncompleted,
    disabled = false
  }: {
    intent: 'login' | 'link';
    csrfToken?: string;
    label: string;
    oncompleted: (result: CompletedResult) => void;
    disabled?: boolean;
  } = $props();

  let running = $state(false);
  let cancelling = $state(false);
  let message = $state('');
  let loginURL = $state('');
  let activeFlowID = '';
  let activeBrowserSecret = '';
  let pendingStart: Promise<NextcloudFlowStart> | null = null;
  let runID = 0;
  let popup: Window | null = null;

  onDestroy(() => {
    runID += 1;
    const active = takeActiveFlow();
    if (active) {
      void cancelNextcloudFlow(active.flowID, active.browserSecret, cancellationCSRF());
    }
    closePopup();
  });

  async function begin() {
    if (running || cancelling || disabled) return;
    const currentRun = ++runID;
    running = true;
    message = 'Preparing a secure Nextcloud sign-in…';
    loginURL = '';
    popup = openWaitingWindow();
    try {
      const start = startNextcloudFlow(intent, csrfToken);
      pendingStart = start;
      const flow = await start.finally(() => {
        if (pendingStart === start) pendingStart = null;
      });
      if (currentRun !== runID) {
        await cancelNextcloudFlow(flow.flow_id, flow.browser_secret, cancellationCSRF());
        return;
      }
      activeFlowID = flow.flow_id;
      activeBrowserSecret = flow.browser_secret;
      loginURL = flow.login_url;
      if (popup && !popup.closed) {
        popup.location.replace(flow.login_url);
      }
      message = popup
        ? 'Finish authorizing Carlina in the Nextcloud window. This page will continue automatically.'
        : 'Open Nextcloud below, authorize Carlina, then return to this page.';
      const completed = await waitForCompletion(
        flow.flow_id,
        flow.browser_secret,
        Date.parse(flow.expires_at),
        currentRun
      );
      if (!completed || currentRun !== runID) return;
      takeActiveFlow();
      message = intent === 'link' ? 'Nextcloud is connected.' : 'Nextcloud sign-in complete.';
      closePopup();
      oncompleted(completed);
    } catch (error) {
      if (currentRun !== runID) return;
      if (popup && !popup.closed && !loginURL) popup.close();
      message = flowErrorMessage(error);
      const active = takeActiveFlow();
      if (active) {
        try {
          await cancelNextcloudFlow(active.flowID, active.browserSecret, cancellationCSRF());
        } catch {
          // The primary error remains more useful; terminal flows reject cancellation.
        }
      }
    } finally {
      if (currentRun === runID) running = false;
    }
  }

  async function waitForCompletion(
    flowID: string,
    browserSecret: string,
    expiresAt: number,
    currentRun: number
  ): Promise<CompletedResult | null> {
    while (currentRun === runID && Date.now() < expiresAt) {
      await delay(3000);
      if (currentRun !== runID) return null;
      try {
        const result = await pollNextcloudFlow(flowID, browserSecret, intent === 'link' ? csrfToken : '');
        if (result.state === 'completed') return result;
      } catch (error) {
        if (
          error instanceof APIError &&
          (error.code === 'nextcloud_remote_failed' || error.code === 'nextcloud_timeout')
        ) {
          message = 'Nextcloud is temporarily slow or unavailable; Carlina is still waiting safely.';
          continue;
        }
        throw error;
      }
    }
    throw new APIError('The Nextcloud authorization window expired.', 410, 'nextcloud_flow_expired');
  }

  async function cancel() {
    runID += 1;
    running = false;
    cancelling = true;
    message = 'Cancelling Nextcloud authorization…';
    loginURL = '';
    closePopup();
    try {
      let active = takeActiveFlow();
      if (!active && pendingStart) {
        const flow = await pendingStart;
        active = { flowID: flow.flow_id, browserSecret: flow.browser_secret };
      }
      if (active) {
        await cancelNextcloudFlow(active.flowID, active.browserSecret, cancellationCSRF());
      }
      message = 'Nextcloud authorization was cancelled.';
    } catch (error) {
      message =
        error instanceof APIError && (error.status === 409 || error.status === 410)
          ? 'Nextcloud authorization was already closed.'
          : 'Carlina stopped polling, but could not confirm cancellation; the flow will expire automatically.';
    } finally {
      cancelling = false;
    }
  }

  function takeActiveFlow(): { flowID: string; browserSecret: string } | null {
    if (!activeFlowID || !activeBrowserSecret) return null;
    const active = { flowID: activeFlowID, browserSecret: activeBrowserSecret };
    activeFlowID = '';
    activeBrowserSecret = '';
    return active;
  }

  function cancellationCSRF() {
    return intent === 'link' ? csrfToken : '';
  }

  function closePopup() {
    if (popup && !popup.closed) popup.close();
    popup = null;
  }

  function openWaitingWindow(): Window | null {
    const opened = window.open('about:blank', '_blank', 'popup,width=720,height=760');
    if (!opened) return null;
    try {
      opened.opener = null;
      opened.document.title = 'Opening Nextcloud…';
      opened.document.body.textContent = 'Carlina is preparing a secure Nextcloud authorization request…';
    } catch {
      // Navigation may have started already; the server-pinned URL is assigned next.
    }
    return opened;
  }

  function flowErrorMessage(error: unknown): string {
    if (error instanceof APIError) {
      if (error.code === 'nextcloud_identity_not_linked') {
        return 'This Nextcloud account is not linked yet. Sign in with your Carlina password, then connect it from Your account.';
      }
      if (error.code === 'nextcloud_flow_expired') {
        return 'The authorization window expired. Start again when you are ready.';
      }
      if (error.code === 'nextcloud_identity_conflict') {
        return 'That Nextcloud identity is already connected to another Carlina account.';
      }
      if (error.code === 'nextcloud_rate_limited') {
        return 'Too many authorization attempts are active. Wait a minute, then try again.';
      }
    }
    return 'Nextcloud authorization could not be completed. No credential was left in this browser.';
  }

  function delay(milliseconds: number) {
    return new Promise<void>((resolve) => window.setTimeout(resolve, milliseconds));
  }
</script>

<div class="nextcloud-flow-action">
  <button class="secondary-action" type="button" onclick={begin} disabled={running || cancelling || disabled}>
    {cancelling ? 'Cancelling…' : running ? 'Waiting for Nextcloud…' : label}
  </button>
  {#if loginURL && running}
    <a href={loginURL} target="_blank" rel="noreferrer">Open the Nextcloud authorization window</a>
  {/if}
  {#if running}
    <button class="quiet-action" type="button" onclick={() => void cancel()}>Cancel</button>
  {/if}
  {#if message}<p class:success={message.endsWith('complete.') || message.endsWith('connected.')} aria-live="polite">{message}</p>{/if}
</div>
