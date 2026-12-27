<script lang="ts">
  import { onDestroy, tick } from 'svelte';
  import {
    APIError,
    createInitialLibrary,
    getSession,
    getOnboardingLibraryPreview,
    initialLibraryErrorMessage,
    onboardingLibraryPreviewErrorMessage,
    type AuthenticatedSession,
    type DerivativeOutputFormat,
    type DerivativePolicySelection,
    type JPEGCompatibility,
    type DerivativeQuality,
    type OnboardingLibraryPreview
  } from './auth';
  import { summarizeDerivativePolicy, summarizePolicyRefinementTargets } from './onboarding-preview';

  const fallbackOrder: DerivativeOutputFormat[] = ['jxl', 'avif', 'jpeg'];
  const previewRequestTimeoutMS = 8_000;
  const formatLabels: Record<DerivativeOutputFormat, string> = {
    jxl: 'JPEG XL',
    avif: 'AVIF',
    jpeg: 'JPEG'
  };

  let {
    auth,
    oncompleted
  }: {
    auth: AuthenticatedSession;
    oncompleted: (session: AuthenticatedSession) => void;
  } = $props();

  let name = $state('My photos');
  let policyMode = $state<'recommended' | 'advanced'>('recommended');
  let preferredFormat = $state<DerivativeOutputFormat>('jxl');
  let jpegCompatibility = $state<JPEGCompatibility>('on_demand');
  let fallbackJXL = $state(false);
  let fallbackAVIF = $state(false);
  let fallbackJPEG = $state(true);
  let quality = $state<DerivativeQuality>('balanced');
  let submitting = $state(false);
  let refreshing = $state(false);
  let fieldError = $state('');
  let errorMessage = $state('');
  let successMessage = $state('');
  let canRefreshConflict = $state(false);
  let preview = $state<OnboardingLibraryPreview | null>(null);
  let previewLoading = $state(false);
  let previewError = $state('');
  let nameInput = $state<HTMLInputElement>();
  let errorNotice = $state<HTMLParagraphElement>();
  let successNotice = $state<HTMLParagraphElement>();
  let previewRequestController: AbortController | null = null;
  let previewTimer: ReturnType<typeof setTimeout> | undefined;
  let previewGeneration = 0;

  function selectedFallbacks(): DerivativeOutputFormat[] {
    return fallbackOrder.filter((format) => {
      if (format === preferredFormat) return false;
      if (format === 'jxl') return fallbackJXL;
      if (format === 'avif') return fallbackAVIF;
      return fallbackJPEG;
    });
  }

  function selectedDerivativePolicy(): DerivativePolicySelection {
    if (policyMode === 'recommended') return { mode: 'recommended' };
    return {
      mode: 'advanced',
      preferred_format: preferredFormat,
      jpeg_compatibility: jpegCompatibility,
      fallback_formats: selectedFallbacks(),
      quality
    };
  }

  function setPreferredFormat(format: DerivativeOutputFormat) {
    preferredFormat = format;
    if (format !== 'jxl') fallbackJXL = false;
    if (format !== 'avif') fallbackAVIF = false;
    if (format !== 'jpeg') fallbackJPEG = true;
  }

  function automaticWork(): string {
    return summarizePolicyRefinementTargets(selectedDerivativePolicy());
  }

  function onDemandWork(): string {
    if (policyMode === 'recommended') {
      return '2,560-pixel previews, larger previews outside the selected recent coverage, alternate client formats and original-pixel detail are created when requested.';
    }
    const fallbacks = selectedFallbacks().map((format) => formatLabels[format]).join(', ') || 'No alternate browsing format';
    return `${fallbacks} compatibility for larger images, previews outside the recent coverage and original-pixel detail are created when requested.`;
  }

  function qualitativeImpact(): string {
    if (policyMode === 'recommended') return 'Small previews first; no collection-wide 2,560-pixel preparation.';
    return quality === 'maximum' ? 'Moderate storage; higher encode CPU.' : 'Lower background storage and CPU.';
  }

  function schedulePreview(policy: DerivativePolicySelection) {
    previewGeneration += 1;
    const generation = previewGeneration;
    if (previewTimer !== undefined) {
      clearTimeout(previewTimer);
      previewTimer = undefined;
    }
    previewRequestController?.abort();
    previewRequestController = null;
    preview = null;
    previewError = '';
    previewLoading = true;
    previewTimer = setTimeout(() => {
      previewTimer = undefined;
      void loadPreview(policy, generation);
    }, 180);
  }

  async function loadPreview(policy: DerivativePolicySelection, generation: number) {
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), previewRequestTimeoutMS);
    previewRequestController = controller;
    try {
      const result = await getOnboardingLibraryPreview(policy, auth.csrf_token, fetch, controller.signal);
      if (generation !== previewGeneration || controller.signal.aborted) return;
      preview = result;
    } catch (error) {
      if (generation !== previewGeneration || controller.signal.aborted) return;
      previewError = onboardingLibraryPreviewErrorMessage(error);
    } finally {
      clearTimeout(timeout);
      if (generation === previewGeneration && previewRequestController === controller) {
        previewRequestController = null;
        previewLoading = false;
      }
    }
  }

  $effect(() => {
    schedulePreview(selectedDerivativePolicy());
  });

  onDestroy(() => {
    previewGeneration += 1;
    if (previewTimer !== undefined) clearTimeout(previewTimer);
    previewRequestController?.abort();
  });

  async function focusError() {
    await tick();
    errorNotice?.focus();
  }

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (submitting || refreshing) return;

    const submittedName = name.trim();
    fieldError = '';
    errorMessage = '';
    successMessage = '';
    canRefreshConflict = false;
    if (submittedName.length < 1 || submittedName.length > 200) {
      fieldError = 'Enter a library name between 1 and 200 characters.';
      await tick();
      nameInput?.focus();
      return;
    }

    submitting = true;
    try {
      const result = await createInitialLibrary(submittedName, selectedDerivativePolicy(), auth.csrf_token);
      const refreshed = await getSession();
      if (!refreshed.authenticated || refreshed.memberships.length === 0) {
        throw new Error('The session did not include the newly created library.');
      }
      successMessage = result.created ? 'Your first library is ready.' : 'Your library is ready.';
      await tick();
      successNotice?.focus();
      oncompleted(refreshed);
    } catch (error) {
      canRefreshConflict = error instanceof APIError && error.status === 409;
      errorMessage = initialLibraryErrorMessage(error);
      await focusError();
    } finally {
      submitting = false;
    }
  }

  async function refreshSession() {
    if (submitting || refreshing) return;
    refreshing = true;
    errorMessage = '';
    canRefreshConflict = false;
    try {
      const refreshed = await getSession();
      if (!refreshed.authenticated) throw new APIError('Your session has expired.', 401, 'session_expired');
      if (refreshed.memberships.length > 0) {
        oncompleted(refreshed);
        return;
      }
      errorMessage =
        'Another administrator may have created the first library. Ask its owner to grant you access, or sign out and use an account that already has access.';
      await focusError();
    } catch (error) {
      errorMessage = initialLibraryErrorMessage(error);
      await focusError();
    } finally {
      refreshing = false;
    }
  }
</script>

<section class="initial-library-onboarding" aria-labelledby="initial-library-title">
  <div class="initial-library-mark" aria-hidden="true">✣</div>
  <span class="eyebrow">First library</span>
  <h1 id="initial-library-title">Your photo library</h1>
  <p class="initial-library-intro">
    Name your library and choose how previews are prepared. You can connect sources and optional AI afterwards.
  </p>

  <form onsubmit={submit} aria-describedby="initial-library-help">
    <label for="initial-library-name">Library name</label>
    <input
      bind:this={nameInput}
      bind:value={name}
      id="initial-library-name"
      name="library-name"
      required
      minlength="1"
      maxlength="200"
      autocomplete="off"
      aria-invalid={fieldError ? 'true' : undefined}
      aria-describedby={fieldError ? 'initial-library-help initial-library-name-error' : 'initial-library-help'}
    />
    <p id="initial-library-help" class="initial-library-help">This name identifies the library throughout your gallery.</p>

    <fieldset class="derivative-policy-group" aria-describedby="derivative-policy-help">
      <legend>Image preparation</legend>
      <p id="derivative-policy-help" class="derivative-policy-help">
        Choose how previews should be prepared. Advanced settings let you start directly in your preferred format. Your browser never changes this library policy automatically.
      </p>
      <label class:policy-option-selected={policyMode === 'recommended'} class="recommended-policy-card">
        <input type="radio" name="derivative-policy-mode" value="recommended" bind:group={policyMode} disabled={submitting || refreshing} />
        <span class="policy-card-content">
          <span class="policy-card-heading"><strong>Quick JPEG previews</strong><span class="policy-recommended">Recommended</span></span>
          <span>Start with fast JPEG previews, then let AVIF versions follow automatically for recent photos. Opened photos stay a priority.</span>
          <span class="policy-card-impact">Balanced storage · balanced CPU</span>
        </span>
      </label>

      <details class="advanced-policy-disclosure">
        <summary>Advanced image preparation</summary>
        <div class="advanced-policy-content">
          <label class="advanced-mode-choice">
            <input type="radio" name="derivative-policy-mode" value="advanced" bind:group={policyMode} disabled={submitting || refreshing} />
            <span><strong>Use chosen format immediately</strong><small>Skip the initial browsing JPEG when possible. Choose the format, quality and compatibility you need; it can take longer to prepare.</small></span>
          </label>
          <div class="advanced-controls" aria-disabled={policyMode !== 'advanced'}>
            <label>Preferred browsing format
                <select value={preferredFormat} onchange={(event) => setPreferredFormat(event.currentTarget.value as DerivativeOutputFormat)} disabled={policyMode !== 'advanced' || submitting || refreshing}>
                <option value="jxl">JPEG XL</option>
                <option value="avif">AVIF</option>
                <option value="jpeg">JPEG</option>
              </select>
            </label>
            <label>JPEG compatibility
              <select bind:value={jpegCompatibility} disabled={policyMode !== 'advanced' || submitting || refreshing}>
                <option value="catalogue">Pre-generate catalogue compatibility</option>
                <option value="on_demand">Create only when a client or feature needs it</option>
              </select>
            </label>
            <label>Encoding tier
              <select bind:value={quality} disabled={policyMode !== 'advanced' || submitting || refreshing}>
                <option value="balanced">Balanced</option>
                <option value="maximum">Maximum quality</option>
              </select>
            </label>
            <fieldset class="fallback-controls">
              <legend>On-demand fallback formats</legend>
              <label class="toggle-control"><input type="checkbox" bind:checked={fallbackJXL} disabled={policyMode !== 'advanced' || preferredFormat === 'jxl' || submitting || refreshing} /> JPEG XL</label>
              <label class="toggle-control"><input type="checkbox" bind:checked={fallbackAVIF} disabled={policyMode !== 'advanced' || preferredFormat === 'avif' || submitting || refreshing} /> AVIF</label>
              <label class="toggle-control"><input type="checkbox" bind:checked={fallbackJPEG} disabled={policyMode !== 'advanced' || preferredFormat !== 'jpeg' || submitting || refreshing} /> JPEG {preferredFormat !== 'jpeg' ? '(required)' : ''}</label>
            </fieldset>
          </div>
        </div>
      </details>
    </fieldset>

    <section class="policy-preview" aria-live="polite" aria-label="Image preparation preview">
      <h2>What will happen</h2>
      <p><strong>Automatic recent previews</strong> {automaticWork()}</p>
      <p class="preparation-coverage">New libraries follow and refine this image policy for the last 30 days, up to 1,000 photos and the newest 100 larger previews. Change the coverage or choose custom outputs in library preparation settings. Older photos can be prepared with historical preparation or when viewed; this automatic refinement covers the recent window.</p>
      <p><strong>On demand</strong> {onDemandWork()}</p>
      <details class="preparation-explanation">
        <summary>Sizes, compatibility and estimates</summary>
        <p class="policy-active-summary"><strong>Your choices</strong> {summarizeDerivativePolicy(selectedDerivativePolicy())}</p>
        <p><strong>At creation</strong> The empty library has no processing work: {preview?.initial_automatic_outputs ?? 0} outputs and {preview?.initial_generated_storage_bytes ?? 0} generated bytes. Adding photographs starts preparation.</p>
        <p><strong>Storage and duration</strong> Exact amounts require representative photographs and measurements. Larger previews and feature-specific inputs are additional work.</p>
        {#if previewLoading}<p class="policy-preview-status">Checking these settings…</p>{:else if previewError}<p class="policy-preview-status">{previewError}</p>{/if}
        <p class="policy-preview-impact">{qualitativeImpact()} No estimated time is shown until the library has measured its own workload.</p>
      </details>
    </section>

    <aside class="derivative-compatibility-note" aria-label="Feature-dependent JPEG work">
      <strong>AI and compatibility.</strong> CPU embeddings and some other features need a JPEG input even when browsing uses another format. These files are requested when the feature or client needs them.
    </aside>

    {#if fieldError}<p id="initial-library-name-error" class="form-message error" role="alert">{fieldError}</p>{/if}
    {#if errorMessage}<p bind:this={errorNotice} class="form-message error" role="alert" tabindex="-1">{errorMessage}</p>{/if}
    {#if successMessage}<p bind:this={successNotice} class="form-message success" role="status" tabindex="-1">{successMessage}</p>{/if}
    <button class="primary-action" type="submit" disabled={submitting || refreshing}>{submitting ? 'Creating library…' : 'Create library'}</button>
  </form>

  {#if canRefreshConflict}
    <button class="secondary-action initial-library-refresh" type="button" onclick={refreshSession} disabled={submitting || refreshing}>
      {refreshing ? 'Refreshing session…' : 'Refresh session'}
    </button>
  {/if}
</section>

<style>
  .initial-library-onboarding {
    width: min(800px, 100%);
    margin: clamp(28px, 6vh, 72px) auto;
    padding: clamp(28px, 5vw, 56px);
    border: 1px solid var(--line);
    border-radius: 12px;
    background: var(--paper-raised);
  }
  .initial-library-mark { margin-bottom: 24px; color: var(--purple); font-size: 30px; line-height: 1; }
  h1 { margin: 10px 0 18px; font-family: Georgia, 'Times New Roman', serif; font-size: clamp(36px, 5vw, 48px); font-weight: 400; letter-spacing: -0.035em; line-height: 1.12; }
  .initial-library-intro { max-width: 52ch; margin: 0 0 36px; color: var(--ink-soft); font-size: 16px; line-height: 1.75; }
  form { display: grid; gap: 12px; }
  form > label, .derivative-policy-group legend, .advanced-controls > label, .fallback-controls legend { color: var(--ink); font-size: 13px; font-weight: 600; }
  input, select { box-sizing: border-box; min-width: 0; border: 1px solid var(--line-strong); border-radius: 6px; color: var(--ink); background: var(--paper-raised); font: inherit; }
  input:not([type='checkbox']):not([type='radio']), select { width: 100%; min-height: 46px; margin-top: 8px; padding: 10px 13px; font-size: 14px; }
  input:focus, select:focus, summary:focus-visible { outline: 2px solid var(--purple); outline-offset: 3px; }
  .initial-library-help, .derivative-policy-help { margin: 0 0 8px; color: var(--ink-soft); font-size: 13px; line-height: 1.7; }
  .derivative-policy-group { min-width: 0; margin: 24px 0 0; padding: 0; border: 0; }
  .derivative-policy-group legend { padding: 0 0 12px; }
  .recommended-policy-card { display: grid; grid-template-columns: 20px minmax(0, 1fr); gap: 14px; min-width: 0; margin-top: 18px; padding: 20px; border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
  .recommended-policy-card.policy-option-selected { border-color: color-mix(in srgb, var(--purple) 55%, var(--line)); background: color-mix(in srgb, var(--purple-soft) 20%, var(--paper-raised)); }
  .recommended-policy-card > input, .advanced-mode-choice input, .toggle-control input { width: 18px; height: 18px; margin: 3px 0 0; accent-color: var(--purple); }
  .policy-card-content, .policy-card-heading, .advanced-mode-choice span { display: grid; min-width: 0; gap: 9px; color: var(--ink-soft); font-size: 14px; line-height: 1.7; }
  .policy-card-heading { grid-template-columns: minmax(0, 1fr) auto; align-items: center; gap: 12px; color: var(--ink); font-size: 16px; }
  .policy-recommended { color: var(--purple-deep); font-size: 11px; font-weight: 600; white-space: nowrap; }
  .policy-card-impact, .policy-preview-impact { color: var(--ink-soft); font-size: 12px; }
  .advanced-policy-disclosure { min-width: 0; margin-top: 22px; padding: 20px 0; border-top: 1px solid var(--line); border-bottom: 1px solid var(--line); }
  .advanced-policy-disclosure summary, .preparation-explanation summary { box-sizing: border-box; min-height: 44px; padding: 8px 0; cursor: pointer; color: var(--ink); font-size: 14px; font-weight: 600; line-height: 1.6; }
  .advanced-policy-content { display: grid; gap: 24px; margin-top: 24px; }
  .advanced-mode-choice { display: grid; grid-template-columns: 20px minmax(0, 1fr); gap: 14px; color: var(--ink); cursor: pointer; }
  .advanced-mode-choice small { color: var(--ink-soft); font-size: 13px; font-weight: 400; }
  .advanced-controls { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 22px 24px; }
  .advanced-controls[aria-disabled='true'] { opacity: 0.68; }
  .toggle-control { display: flex; align-items: center; gap: 10px; min-height: 44px; color: var(--ink-soft); font-size: 13px; font-weight: 400; line-height: 1.6; }
  .fallback-controls { display: grid; grid-column: 1 / -1; gap: 8px; margin: 0; padding: 18px 0 0; border: 0; border-top: 1px solid var(--line); }
  .fallback-controls legend { padding: 0 12px 0 0; }
  .policy-preview { min-width: 0; margin-top: 24px; padding: 4px 0 0; }
  .policy-preview h2 { margin: 0 0 20px; color: var(--ink); font-family: Georgia, 'Times New Roman', serif; font-size: 25px; font-weight: 400; }
  .policy-preview p { margin: 14px 0; color: var(--ink-soft); font-size: 14px; line-height: 1.75; }
  .policy-preview p strong { display: block; margin-bottom: 5px; color: var(--ink); font-size: 13px; font-weight: 600; }
  .policy-preview .preparation-coverage { font-size: 13px; }
  .preparation-explanation { margin-top: 24px; padding-top: 20px; border-top: 1px solid var(--line); }
  .preparation-explanation p { font-size: 13px; }
  .policy-preview-status { color: var(--ink-soft); font-style: italic; }
  .derivative-compatibility-note { margin: 16px 0; padding: 3px 0 3px 18px; border-left: 2px solid var(--line-strong); color: var(--ink-soft); font-size: 13px; line-height: 1.75; }
  .derivative-compatibility-note strong { color: var(--ink); font-weight: 600; }
  form > button[type='submit'] { justify-self: start; min-height: 48px; padding: 12px 28px; }
  .initial-library-refresh { margin-top: 20px; }
  @media (max-width: 620px) {
    .initial-library-onboarding { margin: 12px auto 28px; padding: 28px 20px; border-color: transparent; background: transparent; }
    .initial-library-intro { font-size: 15px; }
    .advanced-controls { grid-template-columns: minmax(0, 1fr); }
    .policy-card-heading { grid-template-columns: minmax(0, 1fr); gap: 4px; }
    .recommended-policy-card { padding: 18px 14px; }
    form > button[type='submit'] { justify-self: stretch; }
  }
</style>
