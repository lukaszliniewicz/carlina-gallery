<script lang="ts">
  import { onMount } from 'svelte';

  import type { DerivativeOutputFormat, Membership } from './auth';
  import type { LibraryDerivativePolicyStatus } from './library-derivative-policy';
  import {
    activePolicyFormats,
    backgroundPregenerationErrorMessage,
    customPreparationSelectionError,
    getLibraryBackgroundPregeneration,
    reconcileBackgroundPregenerationFormats,
    updateLibraryBackgroundPregeneration,
    type BackgroundPregenerationInput,
    type BackgroundPregenerationMode,
    type BackgroundPregenerationRecipe,
    type BackgroundPregenerationStatus
  } from './background-pregeneration';
  import type { PreparationStatusState } from './preparation-activity';
  import { summarizePolicyPreparationTargets, summarizePolicyRefinementTargets } from './onboarding-preview';

  const recipes: BackgroundPregenerationRecipe[] = ['micro', 'dense', 'tile', 'catalogue', 'lightbox'];
  const recipeLabels: Record<BackgroundPregenerationRecipe, string> = {
    micro: 'Small thumbnails · 96 px',
    dense: 'Grid previews · 320 px',
    tile: 'Large cropped tiles · 768 px',
    catalogue: 'Full-frame previews · up to 768 px',
    lightbox: 'Opened-photo previews · up to 1,440 px'
  };
  const formatLabels = { jxl: 'JPEG XL', avif: 'AVIF', jpeg: 'JPEG' } as const;

  let {
    membership,
    csrfToken,
    policy,
    onstatuschange
  }: {
    membership: Membership;
    csrfToken: string;
    policy: LibraryDerivativePolicyStatus;
    onstatuschange?: (status: PreparationStatusState<BackgroundPregenerationStatus> | null) => void;
  } = $props();

  let status = $state<BackgroundPregenerationStatus | null>(null);
  let mode = $state<BackgroundPregenerationMode>('policy_refinement');
  let selectedRecipes = $state<BackgroundPregenerationRecipe[]>(['micro', 'dense', 'catalogue', 'lightbox']);
  let selectedFormats = $state<DerivativeOutputFormat[]>([]);
  let recentDays = $state(30);
  let recentLimit = $state(1000);
  let lightboxRecentLimit = $state(100);
  let maxOutstanding = $state(64);
  let maxSchedulePerPass = $state(2);
  let advancedExpanded = $state(false);
  let loading = $state(false);
  let saving = $state(false);
  let errorMessage = $state('');
  let successMessage = $state('');
  let disposed = false;
  let requestGeneration = 0;
  let activeController: AbortController | undefined;
  let observedPolicyGeneration: number | undefined;

  const policyFormats = $derived(policy.state === 'active' ? activePolicyFormats(policy.selection) : []);
  const unavailableSelectedFormats = $derived(
    reconcileBackgroundPregenerationFormats(selectedFormats, policyFormats).unavailable
  );
  const formatSelectionConflict = $derived(mode === 'selected' && unavailableSelectedFormats.length > 0);
  const customSelectionError = $derived(mode === 'selected' && policy.state === 'active'
    ? customPreparationSelectionError(policy.selection, selectedRecipes, selectedFormats)
    : '');
  const statusGeneration = $derived(status?.generation ?? 0);
  const controlsDisabled = $derived(loading || saving);

  function publishStatus(nextStatus: PreparationStatusState<BackgroundPregenerationStatus> | null) {
    onstatuschange?.(nextStatus);
  }

  onMount(() => {
    disposed = false;
    void loadStatus();
    return () => {
      disposed = true;
      requestGeneration += 1;
      activeController?.abort();
      activeController = undefined;
      publishStatus(null);
    };
  });

  $effect(() => {
    const nextGeneration = policy.generation;
    if (observedPolicyGeneration === undefined) {
      observedPolicyGeneration = nextGeneration;
      return;
    }
    if (nextGeneration !== observedPolicyGeneration && !disposed) {
      observedPolicyGeneration = nextGeneration;
      publishStatus({ state: 'loading' });
      void loadStatus();
    }
  });

  function beginRequest() {
    requestGeneration += 1;
    activeController?.abort();
    activeController = new AbortController();
    return { generation: requestGeneration, signal: activeController.signal };
  }

  function requestIsCurrent(generation: number, signal: AbortSignal) {
    return !disposed && !signal.aborted && requestGeneration === generation;
  }

  function applyStatus(next: BackgroundPregenerationStatus) {
    status = next;
    publishStatus({ state: 'ready', status: next });
    mode = next.mode;
    selectedRecipes = [...next.recipes];
    selectedFormats = reconcileBackgroundPregenerationFormats(next.formats, policyFormats).selected;
    recentDays = next.recent_days;
    recentLimit = next.recent_limit;
    lightboxRecentLimit = next.lightbox_recent_limit;
    maxOutstanding = next.max_outstanding;
    maxSchedulePerPass = next.max_schedule_per_pass;
  }

  async function loadStatus() {
    if (disposed) return;
    const request = beginRequest();
    publishStatus({ state: 'loading' });
    loading = true;
    errorMessage = '';
    try {
      const next = await getLibraryBackgroundPregeneration(membership.library_id, fetch, request.signal);
      if (!requestIsCurrent(request.generation, request.signal)) return;
      applyStatus(next);
    } catch (error) {
      if (!requestIsCurrent(request.generation, request.signal)) return;
      publishStatus({ state: 'unavailable' });
      errorMessage = backgroundPregenerationErrorMessage(error);
    } finally {
      if (requestIsCurrent(request.generation, request.signal)) loading = false;
    }
  }

  function numberValue(value: string, fallback: number): number {
    const parsed = Number(value);
    return Number.isSafeInteger(parsed) ? parsed : fallback;
  }

  function chooseMode(nextMode: BackgroundPregenerationMode) {
    if (nextMode === 'selected') {
      advancedExpanded = true;
      if (selectedRecipes.length === 0) selectedRecipes = ['micro', 'dense', 'catalogue', 'lightbox'];
      if (selectedFormats.length === 0 && policy.state === 'active') {
        const selection = policy.selection;
        selectedFormats = selection.mode === 'recommended'
          ? ['avif', 'jpeg']
          : selection.preferred_format !== 'jpeg' && selection.jpeg_compatibility === 'catalogue'
            ? [selection.preferred_format, 'jpeg']
            : [selection.preferred_format];
      }
    }
    mode = nextMode;
    errorMessage = '';
    successMessage = '';
  }

  function toggleRecipe(recipe: BackgroundPregenerationRecipe, enabled: boolean) {
    if (mode !== 'selected') return;
    selectedRecipes = enabled
      ? [...new Set([...selectedRecipes, recipe])]
      : selectedRecipes.filter((item) => item !== recipe);
  }

  function toggleFormat(format: 'jxl' | 'avif' | 'jpeg', enabled: boolean) {
    if (mode !== 'selected' || !policyFormats.includes(format)) return;
    selectedFormats = enabled
      ? [...new Set([...selectedFormats, format])]
      : selectedFormats.filter((item) => item !== format);
  }

  function selectedRecipesForSave(): BackgroundPregenerationRecipe[] {
    return mode === 'selected' ? recipes.filter((recipe) => selectedRecipes.includes(recipe)) : [];
  }

  function selectedFormatsForSave(): DerivativeOutputFormat[] {
    return mode === 'selected' ? [...selectedFormats] : [];
  }

  function buildInput(expectedGeneration: number): BackgroundPregenerationInput {
    const boundedRecentLimit = Math.max(1, Math.min(5000, numberValue(String(recentLimit), 1000)));
    return {
      expected_generation: expectedGeneration,
      profile: {
        mode,
        recipes: selectedRecipesForSave(),
        formats: selectedFormatsForSave(),
        recent_days: Math.max(1, Math.min(365, numberValue(String(recentDays), 30))),
        recent_limit: boundedRecentLimit,
        lightbox_recent_limit: Math.max(0, Math.min(boundedRecentLimit, numberValue(String(lightboxRecentLimit), 100))),
        max_outstanding: Math.max(1, Math.min(512, numberValue(String(maxOutstanding), 64))),
        max_schedule_per_pass: Math.max(1, Math.min(16, numberValue(String(maxSchedulePerPass), 2)))
      }
    };
  }

  async function save() {
    if (!status || saving || loading || disposed) return;
    if (customSelectionError) {
      errorMessage = customSelectionError;
      successMessage = '';
      return;
    }
    if (formatSelectionConflict) {
      errorMessage = 'The current selection includes a format that the active policy no longer permits. Reload settings before saving.';
      successMessage = '';
      return;
    }
    const request = beginRequest();
    publishStatus({ state: 'loading' });
    saving = true;
    errorMessage = '';
    successMessage = '';
    try {
      await updateLibraryBackgroundPregeneration(
        membership.library_id,
        buildInput(status.generation),
        csrfToken,
        { fetcher: fetch, signal: request.signal }
      );
      if (!requestIsCurrent(request.generation, request.signal)) return;
      successMessage = 'Background image preparation saved.';
      await loadStatus();
      if (!disposed) saving = false;
    } catch (error) {
      if (!requestIsCurrent(request.generation, request.signal)) return;
      publishStatus({ state: 'unavailable' });
      errorMessage = backgroundPregenerationErrorMessage(error, 'save');
    } finally {
      if (requestIsCurrent(request.generation, request.signal)) saving = false;
    }
  }
</script>

<section
  id={`background-pregeneration-panel-${membership.library_id}`}
  class="background-pregeneration-panel"
  aria-labelledby={`background-pregeneration-${membership.library_id}`}
  tabindex="-1"
>
  <header class="background-pregeneration-heading">
    <div>
      <span class="eyebrow">Background preparation</span>
      <h3 id={`background-pregeneration-${membership.library_id}`}>Recent-photo preparation</h3>
    </div>
  </header>
  <p class="settings-note">Prepare useful previews first, then let the preferred format follow automatically. Coverage and processing limits apply to the selected recent photos; historical preparation is a separate action.</p>
  {#if loading && !status}
    <p class="settings-note" role="status" aria-live="polite">Loading background preparation…</p>
  {:else if status}
    <fieldset class="background-pregeneration-modes" disabled={controlsDisabled}>
      <legend>How should recent photos be prepared?</legend>
      <label class:chosen={mode === 'policy_refinement'}>
        <input type="radio" name={`background-pregeneration-mode-${membership.library_id}`} checked={mode === 'policy_refinement'} onchange={() => chooseMode('policy_refinement')} />
        <span><strong>Follow and refine · recommended</strong><small>Follow image policy: publish useful initial previews, then prepare the preferred versions automatically.</small></span>
      </label>
      <label class:chosen={mode === 'policy'}>
        <input type="radio" name={`background-pregeneration-mode-${membership.library_id}`} checked={mode === 'policy'} onchange={() => chooseMode('policy')} />
        <span><strong>Primary outputs only</strong><small>Prepare the policy’s initial preview formats without the automatic refinement pass. Other fallback formats stay on demand.</small></span>
      </label>
      <label class:chosen={mode === 'off'}>
        <input type="radio" name={`background-pregeneration-mode-${membership.library_id}`} checked={mode === 'off'} onchange={() => chooseMode('off')} />
        <span><strong>Off</strong><small>Only visible or explicitly requested previews are prepared.</small></span>
      </label>
      <label class:chosen={mode === 'selected'}>
        <input type="radio" name={`background-pregeneration-mode-${membership.library_id}`} checked={mode === 'selected'} onchange={() => chooseMode('selected')} />
        <span><strong>Choose sizes and formats</strong><small>Override the automatic choices with the permitted outputs selected below.</small></span>
      </label>
      <label class:chosen={mode === 'all'}>
        <input type="radio" name={`background-pregeneration-mode-${membership.library_id}`} checked={mode === 'all'} onchange={() => chooseMode('all')} />
        <span><strong>Every permitted format</strong><small>Include all allowed sizes and fallback formats for recent photos. This can use substantially more processing and storage.</small></span>
      </label>
    </fieldset>

    <details class="background-pregeneration-advanced" bind:open={advancedExpanded}>
      <summary>Custom outputs and processing limits</summary>
      <div class="background-pregeneration-editor">
        <fieldset class="background-pregeneration-options" disabled={controlsDisabled || mode !== 'selected'}>
          <legend>Preview sizes</legend>
          {#each recipes as recipe (recipe)}
            <label><input type="checkbox" checked={selectedRecipes.includes(recipe)} onchange={(event) => toggleRecipe(recipe, event.currentTarget.checked)} /> <span>{recipeLabels[recipe]}</span></label>
          {/each}
          <p class="settings-note">The screen derivative and IIIF Original pixels are never part of background preparation. Lightbox is the larger, shallower set.</p>
        </fieldset>
        <fieldset class="background-pregeneration-options" disabled={controlsDisabled || mode !== 'selected'}>
          <legend>Formats to prepare automatically</legend>
          {#each policyFormats as format (format)}
            <label><input type="checkbox" checked={selectedFormats.includes(format)} onchange={(event) => toggleFormat(format, event.currentTarget.checked)} /> <span>{formatLabels[format]}</span></label>
          {/each}
          {#if policyFormats.length === 0}<p class="settings-note">No active policy format is available yet.</p>{/if}
          {#if unavailableSelectedFormats.length}
            <p class="form-message error" role="alert">Current settings also include {unavailableSelectedFormats.map((format) => formatLabels[format]).join(', ')}, which the active policy does not permit. Reload before saving.</p>
          {/if}
        </fieldset>
        <div class="background-pregeneration-numbers">
          <label><span>Recent window (days)</span><input type="number" min="1" max="365" step="1" bind:value={recentDays} disabled={controlsDisabled} /></label>
          <label><span>Recent photos for small recipes</span><input type="number" min="1" max="5000" step="1" bind:value={recentLimit} disabled={controlsDisabled} /></label>
          <label><span>Newest lightbox photos</span><input type="number" min="0" max={recentLimit} step="1" bind:value={lightboxRecentLimit} disabled={controlsDisabled} /></label>
          <label><span>Maximum outstanding work</span><input type="number" min="1" max="512" step="1" bind:value={maxOutstanding} disabled={controlsDisabled} /></label>
          <label><span>Maximum photos added per pass</span><input type="number" min="1" max="16" step="1" bind:value={maxSchedulePerPass} disabled={controlsDisabled} /></label>
          <p class="settings-note">This controls how quickly work is added. Worker concurrency is bounded separately by the installation. These limits do not change the photo's chosen quality or format.</p>
        </div>
      </div>
    </details>

    {#if mode === 'policy_refinement'}
      <p class="settings-note"><strong>Automatic sequence</strong> {policy.state === 'active' ? summarizePolicyRefinementTargets(policy.selection, lightboxRecentLimit > 0) : 'Activate an image policy to see its automatic sequence.'}</p>
      <details class="background-pregeneration-explanation"><summary>Coverage, readiness and retained previews</summary><p class="settings-note">Each photo moves on when its initial previews are ready; another photo’s failure does not hold it back. Changing these settings or turning preparation off does not remove completed images. Initial JPEGs are retained, including required compatibility and AI inputs. This recent-photo sequence does not start a whole-library format conversion.</p></details>
    {:else if mode === 'policy'}
      <p class="settings-note"><strong>Automatic outputs</strong> {policy.state === 'active' ? summarizePolicyPreparationTargets(policy.selection, lightboxRecentLimit > 0) : 'Activate an image policy to see its automatic outputs.'}</p>
      <details class="background-pregeneration-explanation"><summary>How formats and JPEG fallbacks work</summary><p class="settings-note">Changing the image policy updates these choices automatically. A scan finishing does not start a collection-wide format conversion or delete existing JPEGs. CPU embeddings and other features request their exact JPEG input separately.</p></details>
    {:else if mode === 'all'}
      <p class="settings-note">All permitted preview sizes and formats, including fallbacks, are included within the recent-photo and processing limits. The 2,560-pixel screen preview and original-pixel tiles remain on demand.</p>
    {:else if mode === 'selected'}
      <p class="settings-note">Your explicit size and format choices override automatic preparation. Selecting a fallback here prepares it in advance; leaving it out keeps it available on demand.</p>
    {/if}
    {#if customSelectionError}<p class="form-message error" role="alert">{customSelectionError}</p>{/if}
    {#if errorMessage}<p class="form-message error" role="alert">{errorMessage} <button class="quiet-action" type="button" onclick={() => void loadStatus()} disabled={controlsDisabled}>Reload settings</button></p>{/if}
    {#if successMessage}<p class="form-message success" role="status" aria-live="polite">{successMessage}</p>{/if}
    <button class="primary-action" type="button" onclick={() => void save()} disabled={controlsDisabled || statusGeneration < 1 || formatSelectionConflict || Boolean(customSelectionError)}>{saving ? 'Saving…' : 'Save background preparation'}</button>
  {/if}
</section>

<style>
  .background-pregeneration-panel { display: grid; gap: 20px; padding-top: 28px; border-top: 1px solid var(--line); }
  .background-pregeneration-heading h3 { margin: 6px 0 0; font-family: Georgia, 'Times New Roman', serif; font-size: 23px; font-weight: 400; line-height: 1.3; }
  .background-pregeneration-panel > p, .background-pregeneration-panel .settings-note { margin: 0; max-width: 75ch; color: var(--ink-soft); font-size: 14px; line-height: 1.75; }
  .background-pregeneration-modes, .background-pregeneration-options { display: grid; gap: 4px; min-width: 0; margin: 0; padding: 0; border: 0; }
  .background-pregeneration-options { align-content: start; }
  .background-pregeneration-modes legend, .background-pregeneration-options legend { margin-bottom: 14px; color: var(--ink); font-size: 13px; font-weight: 600; }
  .background-pregeneration-modes label { display: grid; grid-template-columns: 20px minmax(0, 1fr); align-items: start; gap: 14px; padding: 16px; border: 1px solid transparent; border-bottom-color: var(--line); border-radius: 6px; cursor: pointer; }
  .background-pregeneration-modes label.chosen { border-color: color-mix(in srgb, var(--purple) 40%, var(--line)); background: color-mix(in srgb, var(--purple-soft) 14%, transparent); }
  .background-pregeneration-modes input { width: 18px; height: 18px; margin: 4px 0 0; accent-color: var(--purple); }
  .background-pregeneration-modes label span { display: grid; gap: 7px; }
  .background-pregeneration-modes strong { color: var(--ink); font-size: 14px; font-weight: 600; line-height: 1.5; }
  .background-pregeneration-modes small { max-width: 68ch; color: var(--ink-soft); font-size: 13px; line-height: 1.65; }
  .background-pregeneration-advanced, .background-pregeneration-explanation { padding-top: 20px; border-top: 1px solid var(--line); }
  .background-pregeneration-advanced summary, .background-pregeneration-explanation summary { box-sizing: border-box; min-height: 44px; padding: 8px 0; color: var(--ink); cursor: pointer; font-size: 14px; font-weight: 600; line-height: 1.6; }
  summary:focus-visible, input:focus-visible { outline: 2px solid var(--purple); outline-offset: 3px; }
  .background-pregeneration-explanation p { margin-top: 16px !important; }
  .background-pregeneration-editor { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 28px; padding-top: 24px; }
  .background-pregeneration-options label { display: flex; align-items: center; gap: 10px; min-height: 44px; color: var(--ink-soft); font-size: 13px; line-height: 1.65; cursor: pointer; }
  .background-pregeneration-options input { width: 17px; height: 17px; accent-color: var(--purple); }
  .background-pregeneration-options .settings-note { margin-top: 12px; font-size: 13px; }
  .background-pregeneration-numbers { display: grid; grid-column: 1 / -1; grid-template-columns: repeat(auto-fit, minmax(180px, 1fr)); gap: 20px 24px; padding-top: 24px; border-top: 1px solid var(--line); }
  .background-pregeneration-numbers label { display: grid; gap: 9px; color: var(--ink-soft); font-size: 13px; font-weight: 500; line-height: 1.6; }
  .background-pregeneration-numbers input { box-sizing: border-box; width: 100%; min-width: 0; min-height: 44px; padding: 10px 12px; border: 1px solid var(--line-strong); border-radius: 6px; color: var(--ink); background: var(--paper-raised); font-size: 14px; }
  .background-pregeneration-numbers > p { grid-column: 1 / -1; font-size: 13px !important; }
  .background-pregeneration-panel > button { justify-self: start; min-height: 46px; margin-top: 4px; padding: 12px 24px; }
  .background-pregeneration-panel .form-message { margin: 0; font-size: 13px; line-height: 1.65; }
  .background-pregeneration-panel .form-message button { margin-left: 5px; }
  @media (max-width: 700px) {
    .background-pregeneration-editor { grid-template-columns: minmax(0, 1fr); }
    .background-pregeneration-modes label { padding: 16px 12px; }
    .background-pregeneration-panel > button { justify-self: stretch; }
  }
</style>
