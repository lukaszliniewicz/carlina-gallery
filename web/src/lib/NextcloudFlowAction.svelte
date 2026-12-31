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
  import { t } from './text';

  type CompletedResult = Exclude<NextcloudPollResult, { state: 'pending' }>;

  let {
    intent,
    csrfToken = '',
    label,
    main = false,
    oncompleted,
    disabled = false
  }: {
    intent: 'login' | 'link';
    csrfToken?: string;
    label: string;
    /** Whether this is what the page is for. */
    main?: boolean;
    oncompleted: (result: CompletedResult) => void;
    disabled?: boolean;
  } = $props();

  let running = $state(false);
  let cancelling = $state(false);
  let message = $state('');
  let kind = $state<'error' | ''>('');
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
    kind = '';
    message = t.nextcloudWindow.opening;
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
      message = popup ? t.nextcloudWindow.goOn : t.nextcloudWindow.openYourself;
      const completed = await waitForCompletion(
        flow.flow_id,
        flow.browser_secret,
        Date.parse(flow.expires_at),
        currentRun
      );
      if (!completed || currentRun !== runID) return;
      takeActiveFlow();
      message = '';
      closePopup();
      oncompleted(completed);
    } catch (error) {
      if (currentRun !== runID) return;
      if (popup && !popup.closed && !loginURL) popup.close();
      kind = 'error';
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
          message = t.nextcloudWindow.slow;
          continue;
        }
        throw error;
      }
    }
    throw new APIError(t.nextcloudWindow.expired, 410, 'nextcloud_flow_expired');
  }

  async function cancel() {
    runID += 1;
    running = false;
    cancelling = true;
    message = '';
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
    } catch {
      // Nothing waits for it here any more, and the server forgets it by itself.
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
      opened.document.title = t.nextcloudWindow.opening;
      opened.document.body.textContent = t.nextcloudWindow.opening;
    } catch {
      // Navigation may have started already; the server-pinned URL is assigned next.
    }
    return opened;
  }

  function flowErrorMessage(error: unknown): string {
    if (error instanceof APIError) {
      if (error.code === 'nextcloud_identity_not_linked') {
        return t.nextcloudWindow.notConnected;
      }
      if (error.code === 'nextcloud_flow_expired') {
        return t.nextcloudWindow.expired;
      }
      if (error.code === 'nextcloud_identity_conflict') {
        return t.nextcloudWindow.taken;
      }
      if (error.code === 'nextcloud_rate_limited') {
        return t.nextcloudWindow.tooMany;
      }
    }
    return t.nextcloudWindow.problem;
  }

  function delay(milliseconds: number) {
    return new Promise<void>((resolve) => window.setTimeout(resolve, milliseconds));
  }
</script>

<div>
  <div class="actions">
    <button class={main ? 'primary-action' : 'secondary-action'} type="button" onclick={begin} disabled={running || cancelling || disabled}>
      {running ? t.nextcloudWindow.waiting : label}
    </button>
    {#if running}<button class="quiet-action" type="button" onclick={() => void cancel()}>{t.common.cancel}</button>{/if}
  </div>
  {#if message}
    <p class={['form-message', kind]} role={kind === 'error' ? 'alert' : 'status'}>
      {message}
      {#if loginURL && running}<a href={loginURL} target="_blank" rel="noreferrer">{t.nextcloudWindow.link}</a>{/if}
    </p>
  {/if}
</div>

<style>
  div {
    display: grid;
    gap: 12px;
  }

  .actions {
    display: flex;
  }
</style>
