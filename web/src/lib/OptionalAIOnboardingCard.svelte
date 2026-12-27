<script lang="ts">
  import { onMount, tick } from 'svelte';

  import {
    canContinueInitialLibraryAIOnboarding,
    getOnboardingStatus,
    optionalAIOnboardingErrorMessage,
    skipOptionalAIOnboarding,
    type AuthenticatedSession,
    type OnboardingStatus
  } from './auth';

  let {
    auth,
    runtimeSettingsEnabled = false,
    onopenruntime
  }: {
    auth: AuthenticatedSession;
    runtimeSettingsEnabled?: boolean;
    onopenruntime: () => void;
  } = $props();

  let status = $state<OnboardingStatus | null>(null);
  let loading = $state(false);
  let skipping = $state(false);
  let errorMessage = $state('');
  let errorNotice = $state<HTMLParagraphElement>();

  const canManageOptionalAI = $derived(
    runtimeSettingsEnabled && canContinueInitialLibraryAIOnboarding(auth)
  );
  // The status endpoint itself is restricted to the initial library's
  // creating owner, so a successful status response establishes that scope.
  const hasActiveRuntime = $derived(Boolean(status?.ai_active));
  const skippedForNow = $derived(Boolean(status?.ai_skipped) && !hasActiveRuntime);

  onMount(() => {
    if (canManageOptionalAI) void loadStatus();
  });

  async function focusError() {
    await tick();
    errorNotice?.focus();
  }

  async function loadStatus() {
    if (!canManageOptionalAI || loading || skipping) return;
    loading = true;
    errorMessage = '';
    try {
      status = await getOnboardingStatus();
    } catch (error) {
      errorMessage = optionalAIOnboardingErrorMessage(error);
      await focusError();
    } finally {
      loading = false;
    }
  }

  async function skipForNow() {
    if (!canManageOptionalAI || !status || skipping || loading || hasActiveRuntime) return;
    skipping = true;
    errorMessage = '';
    try {
      // The service returns the authoritative status. This matters if runtime
      // activation wins while the skip request is in flight.
      status = await skipOptionalAIOnboarding(auth.csrf_token);
    } catch (error) {
      errorMessage = optionalAIOnboardingErrorMessage(error);
      await focusError();
    } finally {
      skipping = false;
    }
  }
</script>

{#if canManageOptionalAI && (loading || errorMessage || status)}
  <section class="optional-ai-card" aria-labelledby="optional-ai-title">
    <div class="optional-ai-heading">
      <div>
        <span class="eyebrow">Continue setup</span>
        <h2 id="optional-ai-title">Optional AI</h2>
      </div>
      {#if hasActiveRuntime}<span class="optional-ai-state complete">Active</span>{/if}
      {#if skippedForNow}<span class="optional-ai-state">Skipped for now</span>{/if}
    </div>

    {#if loading && !status}
      <p class="settings-note" aria-live="polite">Checking optional AI setup…</p>
    {:else if errorMessage}
      <p bind:this={errorNotice} class="form-message error" role="alert" tabindex="-1">{errorMessage}</p>
      <button class="secondary-action" type="button" onclick={loadStatus} disabled={loading || skipping}>
        {loading ? 'Retrying…' : 'Retry'}
      </button>
    {:else if status}
      {#if hasActiveRuntime}
        <p class="settings-note">
          An AI provider is configured. Build a search index for each library to make its photos searchable by meaning.
        </p>
        <button class="secondary-action" type="button" onclick={onopenruntime}>Manage AI providers</button>
      {:else if skippedForNow}
        <p class="settings-note">
          AI setup is skipped for now. Your gallery remains fully usable; you can resume the existing setup whenever you are ready.
        </p>
        <button class="primary-action" type="button" onclick={onopenruntime}>Set up AI</button>
      {:else}
        <p class="settings-note">
          Add semantic photo search with the recommended CPU model. Connect the installed local service, then choose a library to index. AI is optional; it never blocks your gallery.
        </p>
        <div class="optional-ai-actions">
          <button class="primary-action" type="button" onclick={onopenruntime}>Continue AI setup</button>
          <button class="secondary-action" type="button" onclick={skipForNow} disabled={skipping}>
            {skipping ? 'Skipping…' : 'Skip for now'}
          </button>
        </div>
      {/if}
    {/if}
  </section>
{/if}

<style>
  .optional-ai-card {
    display: grid;
    gap: 20px;
    margin-bottom: 24px;
    padding: clamp(24px, 3vw, 32px);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
    background: var(--paper-raised);
  }

  .optional-ai-heading {
    display: flex;
    align-items: start;
    justify-content: space-between;
    gap: 16px;
  }

  .optional-ai-heading h2 {
    margin: 3px 0 0;
    font-family: Georgia, 'Times New Roman', serif;
    font-size: clamp(21px, 3vw, 27px);
    font-weight: 500;
  }

  .optional-ai-state {
    flex: none;
    padding: 5px 9px;
    border-radius: 999px;
    color: var(--ink-muted);
    background: var(--paper);
    font-size: 12px;
    font-weight: 700;
  }

  .optional-ai-state.complete {
    color: var(--green-deep, var(--purple-deep));
    background: var(--green-soft, var(--purple-soft));
  }

  .optional-ai-actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 10px;
  }

  @media (max-width: 560px) {
    .optional-ai-heading {
      align-items: stretch;
      flex-direction: column;
    }

    .optional-ai-state {
      align-self: start;
    }

    .optional-ai-actions :global(button) {
      width: 100%;
    }
  }
</style>
