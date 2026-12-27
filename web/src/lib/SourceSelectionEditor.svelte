<script lang="ts">
  import { onMount } from 'svelte';

  import { APIError } from './auth';
  import {
    activateSourceSelectionPolicy,
    cancelSourceSelectionActivation,
    createSourceSelectionPolicy,
    followGeneralSourceSelection,
    getSourceSelectionState,
    previewSourceSelection,
    sourceSelectionDefinitionFromJSON,
    type SourceSelectionAction,
    type SourceSelectionCaseMode,
    type SourceSelectionDefinition,
    type SourceSelectionMatcher,
    type SourceSelectionPolicy,
    type SourceSelectionPreview,
    type SourceSelectionRule,
    type SourceSelectionState,
    type SourceProcessingPurpose
  } from './sources';

  type DraftRule = SourceSelectionRule & { key: number };

  let { sourceID, csrfToken, purpose }: { sourceID: string; csrfToken: string; purpose?: SourceProcessingPurpose } = $props();

  let selection = $state<SourceSelectionState | null>(null);
  let expanded = $state(false);
  let loading = $state(true);
  let busy = $state<'save' | 'preview' | 'activate' | 'cancel' | ''>('');
  let message = $state('');
  let errorMessage = $state('');
  let preview = $state<SourceSelectionPreview | null>(null);
  let pendingActivationID = $state('');
  let folderPath = $state('');
  let samplePaths = $state('');
  let definitionJSON = $state('');
  let nextRuleKey = 1;
  let followGeneralPending = $state(false);
  let live = true;
  let requestGeneration = 0;
  let pollTimer: ReturnType<typeof setTimeout> | undefined;
  let requestDeadline: ReturnType<typeof setTimeout> | undefined;
  let controller = new AbortController();
  let draft = $state({
    name: 'Selection policy',
    default_action: 'include' as SourceSelectionAction,
    case_mode: 'sensitive' as SourceSelectionCaseMode,
    rules: [] as DraftRule[]
  });

  const activePolicy = $derived(selection?.active_policy);
  const editorID = $derived(`${sourceID}-${purpose ?? 'general'}`);
  const title = $derived(purpose === 'embedding' ? 'Semantic search folders' : purpose === 'visual_analysis' ? 'AI description folders' : 'Library inclusion');
  const pendingWork = $derived(selection?.activation && ['queued', 'running', 'cleaning'].includes(selection.activation.state) ? selection.activation : null);
  const maxRules = 128;
  const maxNameBytes = 200;
  const maxPatternBytes = 1024;
  const maxPathBytes = 4096;
  const maxPreviewSamples = 256;

  onMount(() => {
    void loadState(true);
    return () => { live = false; requestGeneration++; controller.abort(); clearTimeout(pollTimer); clearTimeout(requestDeadline); };
  });

  function beginRequest() {
    clearTimeout(pollTimer);
    clearTimeout(requestDeadline); controller.abort();
    const next = new AbortController(); controller = next;
    requestDeadline = setTimeout(() => next.abort(), 20_000);
    return { generation: ++requestGeneration, sourceID, csrfToken, purpose, signal: next.signal };
  }

  function current(request: ReturnType<typeof beginRequest>) {
    return live && request.generation === requestGeneration && request.sourceID === sourceID && request.csrfToken === csrfToken && request.purpose === purpose;
  }

  function schedulePoll() {
    clearTimeout(pollTimer);
    if (!live || !pendingWork) return;
    pollTimer = setTimeout(() => {
      if (!live) return;
      if (busy || document.hidden) { schedulePoll(); return; }
      void loadState(false, true);
    }, 2500);
  }

  function invalidatePreview() { preview = null; pendingActivationID = ''; followGeneralPending = false; }

  function includeAllDefinition(): SourceSelectionDefinition {
    return { name: 'Follow library inclusion', default_action: 'include', case_mode: 'sensitive', rules: [] };
  }

  function newRule(overrides: Partial<SourceSelectionRule> = {}): DraftRule {
    return {
      key: nextRuleKey++,
      action: 'exclude',
      matcher: 'prefix',
      pattern: '',
      ...overrides
    };
  }

  function draftFromPolicy(policy: SourceSelectionPolicy) {
    return {
      name: policy.name,
      default_action: policy.default_action,
      case_mode: policy.case_mode,
      rules: policy.rules.map((rule) =>
        newRule({ action: rule.action, matcher: rule.matcher, pattern: rule.pattern })
      )
    };
  }

  function definition(): SourceSelectionDefinition {
    return {
      name: draft.name,
      default_action: draft.default_action,
      case_mode: draft.case_mode,
      rules: draft.rules.map(({ action, matcher, pattern }) => ({ action, matcher, pattern }))
    };
  }

  function loadJSONProposal() {
    if (busy || pendingWork) return;
    try {
      const proposed = sourceSelectionDefinitionFromJSON(definitionJSON);
      draft = { ...proposed, rules: proposed.rules.map((rule) => newRule(rule)) };
      invalidatePreview(); errorMessage = '';
      message = 'Folder rules loaded into the editor. Test them on the server, then save and activate a version when ready.';
    } catch { errorMessage = 'The JSON proposal is invalid. Paste a selection definition containing name, default_action, case_mode and rules.'; }
  }

  function byteLength(value: string) {
    return new TextEncoder().encode(value).length;
  }

  function hasControlCharacter(value: string) {
    for (const character of value) {
      const code = character.codePointAt(0) ?? 0;
      if (code <= 0x1f || (code >= 0x7f && code <= 0x9f)) return true;
    }
    return false;
  }

  function validateValue(value: string, maximum: number, label: string) {
    if (!value.trim()) return `${label} cannot be empty.`;
    if (byteLength(value) > maximum) return `${label} exceeds the ${maximum}-byte browser limit.`;
    if (hasControlCharacter(value)) return `${label} cannot contain control characters.`;
    return '';
  }

  function validateDefinition() {
    let validationError = validateValue(draft.name, maxNameBytes, 'Policy name');
    if (validationError) return validationError;
    if (draft.rules.length > maxRules) return `A policy can contain at most ${maxRules} rules.`;
    for (let index = 0; index < draft.rules.length; index += 1) {
      validationError = validateValue(
        draft.rules[index].pattern,
        maxPatternBytes,
        `Rule ${index + 1} pattern`
      );
      if (validationError) return validationError;
    }
    return '';
  }

  function validatedSamplePaths() {
    const paths = samplePaths
      .replaceAll('\r', '')
      .split('\n')
      .map((path) => path.trim())
      .filter(Boolean);
    if (paths.length > maxPreviewSamples) {
      return { paths, validationError: `Preview accepts at most ${maxPreviewSamples} sample paths.` };
    }
    for (const path of paths) {
      const validationError = validateValue(path, maxPathBytes, 'Sample path');
      if (validationError) return { paths, validationError };
    }
    return { paths, validationError: '' };
  }

  function updateRule(
    key: number,
    field: 'action' | 'matcher' | 'pattern',
    value: SourceSelectionAction | SourceSelectionMatcher | string
  ) {
    draft = {
      ...draft,
      rules: draft.rules.map((rule) => (rule.key === key ? { ...rule, [field]: value } : rule))
    } as typeof draft;
    invalidatePreview();
  }

  function addRule(rule = newRule()) {
    if (draft.rules.length >= maxRules) {
      errorMessage = `A policy can contain at most ${maxRules} rules.`;
      return;
    }
    draft = { ...draft, rules: [...draft.rules, rule] };
    invalidatePreview();
  }

  function addFolderRule(action: SourceSelectionAction) {
    const validationError = validateValue(folderPath, maxPatternBytes, 'Folder path');
    if (validationError) {
      errorMessage = validationError;
      return;
    }
    addRule(newRule({ action, matcher: 'prefix', pattern: folderPath }));
    folderPath = '';
    errorMessage = '';
  }

  function removeRule(key: number) {
    draft = { ...draft, rules: draft.rules.filter((rule) => rule.key !== key) };
    invalidatePreview();
  }

  function moveRule(key: number, direction: -1 | 1) {
    const index = draft.rules.findIndex((rule) => rule.key === key);
    const destination = index + direction;
    if (index < 0 || destination < 0 || destination >= draft.rules.length) return;
    const rules = [...draft.rules];
    [rules[index], rules[destination]] = [rules[destination], rules[index]];
    draft = { ...draft, rules };
    invalidatePreview();
  }

  async function loadState(resetDraft = false, quiet = false) {
    const request = beginRequest();
    if (!quiet) { loading = true; errorMessage = ''; }
    try {
      const result = await getSourceSelectionState(request.sourceID, fetch, { purpose: request.purpose, signal: request.signal });
      if (!current(request)) return;
      if (pendingWork && result.activation?.state === 'completed') message = 'The new library rules are active and previous processing has been accounted for.';
      selection = result;
      if (resetDraft) draft = result.active_policy ? draftFromPolicy(result.active_policy) : { name: title, default_action: 'include', case_mode: 'sensitive', rules: [] };
    } catch (error) {
      if (current(request)) errorMessage = error instanceof APIError ? error.message : 'Folder rules could not be loaded. Refresh to try again.';
    } finally {
      if (current(request)) { clearTimeout(requestDeadline); loading = false; schedulePoll(); }
    }
  }

  async function saveVersion(event: SubmitEvent) {
    event.preventDefault();
    if (busy || pendingWork) return;
    const validationError = validateDefinition();
    if (validationError) {
      errorMessage = validationError;
      return;
    }
    busy = 'save';
    const request = beginRequest();
    message = '';
    errorMessage = '';
    try {
      const result = await createSourceSelectionPolicy(request.sourceID, definition(), request.csrfToken, fetch, { purpose: request.purpose, signal: request.signal });
      if (!current(request)) return;
      const state = await getSourceSelectionState(request.sourceID, fetch, { purpose: request.purpose, signal: request.signal });
      if (!current(request)) return;
      selection = state;
      draft = draftFromPolicy(result.policy);
      message = result.created
        ? `Selection version ${result.policy.version} was saved. Activate it when ready.`
        : `Selection version ${result.policy.version} already exists.`;
      invalidatePreview();
    } catch (error) {
      if (current(request)) errorMessage = error instanceof APIError ? error.message : 'The folder version could not be saved.';
    } finally {
      if (current(request)) { clearTimeout(requestDeadline); busy = ''; schedulePoll(); }
    }
  }

  async function runPreview(policy?: SourceSelectionPolicy, followGeneral = false) {
    if (busy || pendingWork) return;
    const validationError = validateDefinition();
    const { paths, validationError: sampleValidationError } = validatedSamplePaths();
    if ((!policy && !followGeneral && validationError) || sampleValidationError) {
      errorMessage = validationError || sampleValidationError;
      return;
    }
    busy = 'preview';
    const request = beginRequest();
    message = '';
    errorMessage = '';
    try {
      const result = await previewSourceSelection(
        request.sourceID,
        policy ? { policy_id: policy.id, samples: paths } : { definition: followGeneral ? includeAllDefinition() : definition(), samples: paths },
        request.csrfToken, fetch, { purpose: request.purpose, signal: request.signal }
      );
      if (!current(request)) return;
      preview = result;
      if (policy) { draft = draftFromPolicy(policy); pendingActivationID = policy.id; }
      followGeneralPending = followGeneral;
      message = followGeneral ? 'Review the effect of following library inclusion, then confirm below.' : policy ? 'Review this saved version’s effects before confirming activation.' : 'Preview updated from the server evaluator.';
    } catch (error) {
      if (current(request)) errorMessage = error instanceof APIError ? error.message : 'The folder preview could not be calculated.';
    } finally {
      if (current(request)) { clearTimeout(requestDeadline); busy = ''; schedulePoll(); }
    }
  }

  async function activate(policy: SourceSelectionPolicy) {
    if (busy || pendingWork || pendingActivationID !== policy.id || !selection) return;
    busy = 'activate';
    const request = beginRequest();
    message = '';
    errorMessage = '';
    try {
      const result = await activateSourceSelectionPolicy(request.sourceID, policy.id, request.csrfToken, fetch, { purpose: request.purpose, signal: request.signal, expectedGeneration: selection.selection_generation });
      if (!current(request)) return;
      selection = result.state;
      pendingActivationID = '';
      message = result.activation && !result.activated
        ? 'Preparing this version in the background. The current library rules stay active until preparation finishes.'
        : result.activated ? `Version ${result.state.active_policy?.version ?? policy.version} is active.${purpose ? ' Future processing uses these rules; published results are kept.' : ` ${result.evaluation?.changed ?? 0} inventory decisions changed.`}`
        : 'This version was already active.';
    } catch (error) {
      if (current(request)) errorMessage = error instanceof APIError ? error.message : 'The folder version could not be activated. Refresh its state before trying again.';
    } finally {
      if (current(request)) { clearTimeout(requestDeadline); busy = ''; schedulePoll(); }
    }
  }

  async function resetToGeneral() {
    if (busy || !purpose || !selection || !followGeneralPending) return;
    const request = beginRequest(); busy = 'activate'; errorMessage = '';
    try {
      const result = await followGeneralSourceSelection(request.sourceID, purpose, selection.selection_generation, request.csrfToken, fetch, { signal: request.signal });
      if (!current(request)) return;
      selection = result.state; invalidatePreview();
      message = 'Processing now follows library inclusion. Published results are kept; a new run uses the new scope.';
    } catch (error) { if (current(request)) errorMessage = error instanceof APIError ? error.message : 'The processing rules could not be reset.'; }
    finally { if (current(request)) { clearTimeout(requestDeadline); busy = ''; schedulePoll(); } }
  }

  async function cancelActivation() {
    if (busy || !pendingWork || pendingWork.state === 'cleaning') return;
    const workID = pendingWork.id; const request = beginRequest(); busy = 'cancel'; errorMessage = '';
    try {
      const result = await cancelSourceSelectionActivation(request.sourceID, workID, request.csrfToken, fetch, { signal: request.signal });
      if (!current(request)) return;
      selection = result; message = 'Preparation cancelled. The previously active rules are kept.';
    } catch (error) { if (current(request)) errorMessage = error instanceof APIError ? error.message : 'Preparation could not be cancelled. Refresh its state.'; }
    finally { if (current(request)) { clearTimeout(requestDeadline); busy = ''; schedulePoll(); } }
  }

  function formatDate(value: string) {
    return new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(
      new Date(value)
    );
  }
</script>

<section class="selection-editor" aria-labelledby={`selection-${editorID}`}>
  <div class="selection-summary">
    <div>
      <span class="eyebrow">{title}</span>
      <strong id={`selection-${editorID}`}>
        {#if loading}
          Loading policy…
        {:else if !selection}
          Current rules unavailable
        {:else if activePolicy}
          {activePolicy.name} · v{activePolicy.version} active
        {:else}
          Follows library inclusion
        {/if}
      </strong>
      {#if !loading && selection}
        <small>{selection.policies.length} saved version{selection.policies.length === 1 ? '' : 's'}{selection.activated_at ? ` · activated ${formatDate(selection.activated_at)}` : ''}</small>
      {/if}
    </div>
    <button class="quiet-action" type="button" onclick={() => (expanded = !expanded)} aria-expanded={expanded} aria-controls={`selection-panel-${editorID}`}>
      {expanded ? 'Hide editor' : 'Edit folders'}
    </button>
  </div>

  {#if loading}
    <p class="selection-message" role="status">Loading source selection policy…</p>
  {/if}
  {#if message}<p class="selection-message success" role="status">{message}</p>{/if}
  {#if errorMessage}<p class="selection-message error" role="alert">{errorMessage}</p>{/if}
  {#if pendingWork}
    <div class="policy-progress" role="status">
      <strong>{pendingWork.state === 'cleaning' ? 'New rules are active · finishing previous work' : 'Preparing library rules'}</strong>
      <p>{pendingWork.state === 'cleaning' ? 'Previous processing is being stopped in small batches.' : `${pendingWork.checks_completed.toLocaleString()} path checks completed. Current rules stay active until preparation finishes.`}</p>
      {#if pendingWork.state !== 'cleaning'}<button class="quiet-action" type="button" onclick={() => void cancelActivation()} disabled={busy !== ''}>{busy === 'cancel' ? 'Cancelling…' : 'Cancel preparation'}</button>{/if}
    </div>
  {:else if selection?.activation?.state === 'failed'}
    <p class="selection-message error" role="status">{selection.activation.policy_id === activePolicy?.id ? 'The new rules are active, but cleanup of previous processing stopped.' : 'The last preparation stopped. Your active rules are kept; you can try activating the saved version again.'}</p>
  {/if}

  {#if expanded}
    <div id={`selection-panel-${editorID}`} class="selection-panel">
      <p class="selection-note">{purpose ? 'These rules only narrow library inclusion for this kind of processing. Photos remain browsable and published results are kept. Changing the scope does not start a new run.' : 'Library inclusion decides which source files enter the gallery. Large changes are prepared in the background, then switched as one complete version.'}</p>
      {#if purpose && activePolicy}<button class="quiet-action" type="button" onclick={() => void runPreview(undefined, true)} disabled={busy !== ''}>Preview following library inclusion</button>{/if}

      <form class="selection-form" onsubmit={saveVersion}>
        <fieldset class="selection-fields" disabled={busy !== '' || Boolean(pendingWork)}>
        <div class="selection-definition-fields">
          <label><span>Version name</span><input name="selection_name" bind:value={draft.name} oninput={invalidatePreview} required maxlength={maxNameBytes} autocomplete="off" /></label>
          <label><span>Default decision</span><select bind:value={draft.default_action} onchange={invalidatePreview}><option value="include">Include</option><option value="exclude">Exclude</option></select></label>
          <label><span>Case handling</span><select bind:value={draft.case_mode} onchange={invalidatePreview}><option value="sensitive">Case-sensitive</option><option value="folded">Case-folded</option></select></label>
        </div>
        <p class="selection-note">To include only a few folders, choose Exclude as the default, then add an include rule for each folder. Paths start at this source’s selected root. The last matching rule wins.</p>

        <div class="rules-heading">
          <div><strong>Ordered rules</strong><small>Every matching rule is considered; the final match decides.</small></div>
          <button class="secondary-action" type="button" onclick={() => addRule()} disabled={busy !== '' || draft.rules.length >= maxRules}>Add rule</button>
        </div>
        {#if draft.rules.length === 0}
          <p class="selection-note">No rules yet. The default decision applies to every root-relative path.</p>
        {:else}
          <ol class="selection-rules">
            {#each draft.rules as rule, index (rule.key)}
              <li>
                <span class="rule-ordinal" aria-label={`Rule ${index + 1}`}>{index + 1}</span>
                <label><span>Decision</span><select value={rule.action} onchange={(event) => updateRule(rule.key, 'action', event.currentTarget.value as SourceSelectionAction)}><option value="include">Include</option><option value="exclude">Exclude</option></select></label>
                <label><span>Matcher</span><select value={rule.matcher} onchange={(event) => updateRule(rule.key, 'matcher', event.currentTarget.value as SourceSelectionMatcher)}><option value="exact">Exact path</option><option value="prefix">Folder prefix</option><option value="glob">Glob</option><option value="regex">Regular expression</option></select></label>
                <label class="rule-pattern"><span>Pattern</span><input value={rule.pattern} oninput={(event) => updateRule(rule.key, 'pattern', event.currentTarget.value)} required maxlength={maxPatternBytes} autocomplete="off" /></label>
                <div class="rule-actions" aria-label={`Rule ${index + 1} actions`}>
                  <button class="quiet-action" type="button" onclick={() => moveRule(rule.key, -1)} disabled={busy !== '' || index === 0}>Up</button>
                  <button class="quiet-action" type="button" onclick={() => moveRule(rule.key, 1)} disabled={busy !== '' || index === draft.rules.length - 1}>Down</button>
                  <button class="danger-action" type="button" onclick={() => removeRule(rule.key)} disabled={busy !== ''}>Remove</button>
                </div>
              </li>
            {/each}
          </ol>
        {/if}

        <div class="folder-helper">
          <label><span>Quick folder rule</span><input bind:value={folderPath} maxlength={maxPatternBytes} placeholder="/Archive" autocomplete="off" /></label>
          <button class="quiet-action" type="button" onclick={() => addFolderRule('include')} disabled={busy !== '' || draft.rules.length >= maxRules}>Include folder</button>
          <button class="quiet-action" type="button" onclick={() => addFolderRule('exclude')} disabled={busy !== '' || draft.rules.length >= maxRules}>Exclude folder</button>
        </div>

        <div class="preview-panel">
          <details class="sample-paths"><summary>Test specific paths <span>optional</span></summary><label><span>Sample paths, one per line</span><textarea bind:value={samplePaths} maxlength={maxPathBytes * maxPreviewSamples} placeholder="/2026/holiday/photo.jpg&#10;/Archive/old.jpg" spellcheck="false"></textarea></label></details>
          <button class="secondary-action" type="button" onclick={() => void runPreview()} disabled={busy !== ''}>{busy === 'preview' ? 'Previewing…' : 'Preview current inventory'}</button>
          {#if preview}
            <div class="preview-result">
              <p><strong>{followGeneralPending ? 'Following library inclusion' : purpose ? 'Processing preview' : 'Library preview'}</strong><span>{preview.evaluation.evaluated.toLocaleString()} inventoried paths evaluated{preview.inventory_total !== undefined ? ` of ${preview.inventory_total.toLocaleString()}` : ''}</span></p>
              <dl class="preview-counts"><div><dt>{purpose ? 'Eligible' : 'Included'}</dt><dd>{preview.evaluation.included.toLocaleString()}</dd></div><div><dt>Excluded</dt><dd>{preview.evaluation.excluded.toLocaleString()}</dd></div><div><dt>Changed</dt><dd>{preview.evaluation.changed.toLocaleString()}</dd></div><div><dt>{purpose ? 'Newly excluded' : 'Hidden'}</dt><dd>{preview.evaluation.hidden.toLocaleString()}</dd></div><div><dt>{purpose ? 'Newly eligible' : 'Reactivated'}</dt><dd>{preview.evaluation.reactivated.toLocaleString()}</dd></div></dl>
              {#if purpose && preview.affected_runs !== undefined}<p class="selection-note">{preview.affected_runs.toLocaleString()} active run{preview.affected_runs === 1 ? '' : 's'} {preview.affected_runs === 1 ? 'includes' : 'include'} this source, with {(preview.affected_items ?? 0).toLocaleString()} unfinished item{preview.affected_items === 1 ? '' : 's'}. Work is checked again before processing and publication; published results are kept.</p>{/if}
              <ul class="preview-evaluations">
                {#each preview.caller_decisions as decision (decision.path)}
                  <li class:included={decision.included}>
                    <span>{decision.path}</span><strong>{decision.action}</strong>
                    <small>{decision.general_included === false ? 'Excluded by library inclusion' : decision.winning_rule ? `Rule ${decision.winning_rule.ordinal + 1}: ${decision.winning_rule.matcher} ${decision.winning_rule.pattern}` : 'Default decision'}</small>
                  </li>
                {/each}
              </ul>
              {#if preview.inventory_samples.length > 0}
                <details class="inventory-samples"><summary>Example decisions · {preview.inventory_samples.length} paths</summary>
                <ul class="preview-evaluations">
                  {#each preview.inventory_samples as sample (sample.source_object_id ?? sample.decision.path)}
                    <li class:included={sample.decision.included}>
                      <span>{sample.decision.path}</span><strong>{sample.decision.action}</strong>
                      <small>{sample.decision.general_included === false ? 'Excluded by library inclusion' : sample.decision.winning_rule ? `Rule ${sample.decision.winning_rule.ordinal + 1}: ${sample.decision.winning_rule.matcher} ${sample.decision.winning_rule.pattern}` : 'Default decision'}{sample.previous_action ? ` · previous ${sample.previous_action}` : ''}</small>
                    </li>
                  {/each}
                </ul>
                </details>
              {/if}
              {#if preview.evaluation.truncated}<p class="selection-note preview-limit">This is a bounded preview of the first {preview.evaluation.evaluated.toLocaleString()} paths. Counts describe that subset. Activation applies the rules to the complete inventory.</p>{/if}
              <details class="preview-identity"><summary>Definition identity</summary><code>{preview.digest}</code></details>
            </div>
          {/if}
      {#if followGeneralPending}
        <div class="follow-confirmation"><p>Follow library inclusion for future {purpose === 'embedding' ? 'semantic search indexing' : 'AI descriptions'}? Existing results are kept. Current processing approved under these custom rules will need a fresh run.</p><button class="secondary-action" type="button" onclick={() => void resetToGeneral()} disabled={busy !== ''}>Confirm following library inclusion</button><button class="quiet-action" type="button" onclick={() => { followGeneralPending = false; }} disabled={busy !== ''}>Keep custom rules</button></div>
      {/if}
        </div>

        <details class="selection-json">
          <summary>Use a JSON proposal or MCP assistance</summary>
          <p class="selection-note">An assistant can preview these rules against sample paths with <code>gallery_configuration_preview_selection</code>. Loading JSON only edits this draft. The server’s preview, saved version and explicit activation remain authoritative.</p>
          <label><span>Folder-policy JSON</span><textarea bind:value={definitionJSON} rows="7" spellcheck="false" disabled={busy !== ''} placeholder="Paste the selection definition returned by the assistant"></textarea></label>
          <button class="secondary-action" type="button" onclick={loadJSONProposal} disabled={busy !== '' || !definitionJSON}>Load JSON into editor</button>
          <button class="quiet-action" type="button" onclick={() => { definitionJSON = JSON.stringify(definition(), null, 2); }} disabled={busy !== ''}>Show current draft as JSON</button>
        </details>

        <div class="selection-submit"><button class="primary-action" type="submit" disabled={busy !== ''}>{busy === 'save' ? 'Saving version…' : 'Save version'}</button><button class="quiet-action" type="button" onclick={() => void loadState(false)} disabled={busy !== ''}>Refresh versions</button></div>
        </fieldset>
      </form>

      {#if selection && selection.policies.length > 0}
        <div class="policy-history">
          <strong>Saved versions</strong>
          <ul>
            {#each selection.policies as policy (policy.id)}
              <li class:active={policy.id === activePolicy?.id}>
                <div><strong>{policy.name} · v{policy.version}</strong><small>{formatDate(policy.created_at)}</small></div>
                {#if policy.id === activePolicy?.id}
                  <span class="active-label">Active</span>
                {:else if pendingActivationID === policy.id}
                  <div class="activation-confirmation"><span>{purpose ? 'Use these rules for future processing? Published results are kept.' : 'Apply this complete version to the library? Previous processing will stop.'}</span><button class="secondary-action" type="button" onclick={() => void activate(policy)} disabled={busy !== '' || Boolean(pendingWork)}>{busy === 'activate' ? 'Activating…' : 'Confirm activation'}</button><button class="quiet-action" type="button" onclick={() => (pendingActivationID = '')} disabled={busy !== ''}>Cancel</button></div>
                {:else}
                  <button class="quiet-action" type="button" onclick={() => void runPreview(policy)} disabled={busy !== '' || Boolean(pendingWork)}>Preview activation</button>
                {/if}
              </li>
            {/each}
          </ul>
        </div>
      {/if}
    </div>
  {/if}
</section>

<style>
  .selection-editor { grid-column: 1 / -1; min-width: 0; border-top: 1px solid var(--line); }
  .selection-summary, .rules-heading, .folder-helper, .selection-submit, .policy-history > ul > li, .activation-confirmation { display: flex; align-items: center; gap: 16px; }
  .selection-summary { justify-content: space-between; padding: 22px 0; }
  .selection-summary > div, .rules-heading > div, .policy-history > ul > li > div { display: grid; gap: 8px; min-width: 0; }
  .selection-summary strong, .rules-heading strong, .policy-history strong { color: var(--ink); font-size: 14px; font-weight: 600; }
  .selection-summary small, .rules-heading small, .selection-note, .preview-result p span, .policy-history span, .policy-history small { color: var(--ink-soft); font-size: 13px; line-height: 1.8; }
  .selection-message { margin: 0 0 20px; padding: 14px 18px; border-radius: 6px; font-size: 13px; line-height: 1.8; }
  .selection-message.success { color: var(--green); background: rgba(68, 107, 93, 0.08); }
  .selection-message.error { color: var(--danger); background: rgba(174, 102, 94, 0.1); }
  .selection-panel, .selection-form, .selection-fields { display: grid; gap: 28px; min-width: 0; }
  .selection-panel { padding: 8px 0 28px; }
  .selection-fields { margin: 0; padding: 0; border: 0; }
  .selection-note { margin: 0; max-width: 80ch; }
  .selection-definition-fields { display: grid; grid-template-columns: minmax(160px, 1.5fr) minmax(130px, .7fr) minmax(130px, .7fr); gap: 20px; }
  .selection-editor label { display: grid; gap: 10px; min-width: 0; color: var(--ink-soft); font-size: 13px; font-weight: 500; }
  .selection-editor input, .selection-editor select, .selection-editor textarea { box-sizing: border-box; width: 100%; min-width: 0; min-height: 44px; padding: 10px 12px; border: 1px solid var(--line-strong); border-radius: 6px; color: var(--ink); background: var(--paper-raised); font: inherit; }
  .selection-editor textarea { min-height: 100px; resize: vertical; }
  .selection-editor :is(input, select, textarea, summary, button):focus-visible { outline: 2px solid var(--purple); outline-offset: 3px; }
  .selection-editor button { min-height: 44px; padding: 10px 14px; font-size: 13px; line-height: 1.5; }
  .rules-heading { justify-content: space-between; }
  .selection-rules { display: grid; gap: 18px; margin: 0; padding: 0; list-style: none; }
  .selection-rules li { display: grid; grid-template-columns: 20px minmax(90px, .5fr) minmax(130px, .7fr) minmax(150px, 1.4fr) auto; gap: 14px; align-items: end; padding: 20px 0; border-block: 1px solid var(--line); }
  .rule-ordinal { display: grid; min-height: 44px; place-items: center; color: var(--ink-faint); font-size: 13px; }
  .rule-actions { display: flex; align-items: center; gap: 8px; }
  .rule-actions button { padding-inline: 9px; font-size: 12px; }
  .folder-helper { align-items: end; padding: 22px 0; border-block: 1px solid var(--line); }
  .folder-helper label { flex: 1; }
  .preview-panel, .preview-result { display: grid; gap: 20px; }
  .preview-panel { padding: 22px 0; border-block: 1px solid var(--line); }
  .preview-panel > button { justify-self: start; }
  .preview-result p { display: grid; gap: 8px; margin: 0; font-size: 14px; }
  .preview-counts { display: grid; grid-template-columns: repeat(5, minmax(0, 1fr)); gap: 16px; margin: 0; }
  .preview-counts > div { padding: 14px 0; }
  .preview-counts dt { color: var(--ink-soft); font-size: 12px; }
  .preview-counts dd { margin: 10px 0 0; color: var(--ink); font-size: 22px; font-weight: 500; }
  .preview-evaluations { display: grid; gap: 12px; max-height: 320px; margin: 0; padding: 0; overflow: auto; list-style: none; }
  .preview-evaluations li { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 8px 16px; padding: 14px; border-left: 2px solid var(--danger); color: var(--danger); font-size: 13px; }
  .preview-evaluations li.included { border-color: var(--green); color: var(--green); }
  .preview-evaluations span, .preview-evaluations small { overflow-wrap: anywhere; color: var(--ink-soft); }
  .preview-evaluations small { grid-column: 1 / -1; font-size: 12px; }
  .sample-paths summary, .preview-identity summary, .inventory-samples summary, .selection-json summary { min-height: 44px; padding: 10px 0; cursor: pointer; font-size: 13px; line-height: 1.8; color: var(--ink-soft); }
  .sample-paths summary span { margin-left: 8px; font-size: 12px; }
  .sample-paths label { margin-top: 14px; }
  .preview-identity code { overflow-wrap: anywhere; font-size: 12px; }
  .preview-limit { padding: 16px 0; border-block: 1px solid var(--line); }
  .selection-json { padding: 16px 0; border-block: 1px solid var(--line); }
  .selection-json .selection-note { margin: 16px 0; }
  .selection-json textarea { font-family: monospace; font-size: 13px; line-height: 1.8; }
  .selection-json button { margin: 16px 10px 0 0; }
  .selection-submit { justify-content: flex-end; flex-wrap: wrap; }
  .policy-history, .policy-history > ul { display: grid; gap: 18px; }
  .policy-history > ul { margin: 0; padding: 0; list-style: none; }
  .policy-history > ul > li { justify-content: space-between; min-width: 0; padding: 20px 0; border-top: 1px solid var(--line); }
  .policy-history > ul > li > div:first-child { overflow-wrap: anywhere; }
  .active-label { color: var(--green) !important; font-weight: 600; }
  .activation-confirmation { justify-content: flex-end; flex-wrap: wrap; max-width: 52ch; font-size: 13px; line-height: 1.8; }
  .policy-progress, .follow-confirmation { display: grid; gap: 16px; padding: 24px 0; border-block: 1px solid var(--line); }
  .policy-progress p, .follow-confirmation p { max-width: 76ch; margin: 0; color: var(--ink-soft); font-size: 14px; line-height: 1.8; }
  .policy-progress button, .follow-confirmation button { justify-self: start; }
  @media (max-width: 800px) { .selection-definition-fields, .selection-rules li { grid-template-columns: 1fr; } .rule-ordinal { display: none; } .rule-actions { flex-wrap: wrap; } .folder-helper { align-items: stretch; flex-wrap: wrap; } .folder-helper label { flex-basis: 100%; } .preview-counts { grid-template-columns: repeat(2, minmax(0, 1fr)); } .policy-history > ul > li, .selection-summary { align-items: flex-start; flex-direction: column; } .activation-confirmation { justify-content: flex-start; } }
</style>
