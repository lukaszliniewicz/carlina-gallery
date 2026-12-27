<script lang="ts">
  import { onDestroy, onMount, untrack } from 'svelte';
  import { getTaxonomy, taxonomyDisplayPath, type TaxonomyStatus } from './taxonomy-tags';
  import {
    applyAnalysisReviews, prepareAnalysisReviews, MAX_ANALYSIS_REVIEW_ITEMS,
    type AnalysisReviewTarget, type BulkAnalysisEdit, type PreparedAnalysisReview
  } from './bulk-analysis-review';

  let { targets, csrfToken, ondismiss, onchanged }: {
    targets: AnalysisReviewTarget[]; csrfToken: string; ondismiss: () => void; onchanged: () => void;
  } = $props();
  let dialog = $state<HTMLDialogElement | null>(null);
  let field = $state<'caption' | 'ocr' | 'landmarks' | 'tag'>('caption');
  let action = $state<'replace' | 'hide' | 'restore'>('hide');
  let draft = $state('');
  let tagLibraryID = $state(untrack(() => targets[0]?.library_id ?? ''));
  let tagNodeID = $state('');
  let taxonomy = $state<TaxonomyStatus | null>(null);
  let taxonomyLoading = $state(false);
  let taxonomyMessage = $state('');
  let phase = $state<'idle' | 'preparing' | 'saving'>('idle');
  let prepared = $state<PreparedAnalysisReview[] | null>(null);
  let message = $state('');
  let stopRequested = $state(false);
  let controller: AbortController | undefined;
  let taxonomyController: AbortController | undefined;
  let destroyed = false;
  const busy = $derived(phase !== 'idle');
  const libraries = $derived([...new Set(targets.map((target) => target.library_id))]);
  const counts = $derived({
    ready: prepared?.filter((item) => item.state === 'ready').length ?? 0,
    saved: prepared?.filter((item) => item.state === 'saved').length ?? 0,
    unchanged: prepared?.filter((item) => item.state === 'unchanged').length ?? 0,
    unavailable: prepared?.filter((item) => ['unavailable', 'failed'].includes(item.state)).length ?? 0,
    conflict: prepared?.filter((item) => item.state === 'conflict').length ?? 0,
    uncertain: prepared?.filter((item) => item.state === 'uncertain').length ?? 0,
    stopped: prepared?.filter((item) => item.state === 'stopped').length ?? 0
  });
  const tagChoices = $derived((taxonomy?.nodes ?? []).slice().sort((left, right) => taxonomyDisplayPath(left, taxonomy?.nodes ?? []).localeCompare(taxonomyDisplayPath(right, taxonomy?.nodes ?? []))));

  onMount(() => { dialog?.showModal(); });
  onDestroy(() => { destroyed = true; controller?.abort(); taxonomyController?.abort(); });
  function dismiss() {
    if (busy) return;
    dialog?.close(); ondismiss();
  }
  function invalidate() { prepared = null; message = ''; }
  function changeField() {
    invalidate(); draft = '';
    if (field === 'tag') {
      if (action === 'replace') action = 'hide';
      void loadTaxonomy();
    }
  }
  async function loadTaxonomy() {
    taxonomyController?.abort();
    const request = new AbortController(); taxonomyController = request;
    taxonomy = null; tagNodeID = ''; taxonomyMessage = ''; taxonomyLoading = true;
    const timeout = setTimeout(() => request.abort(), 20_000);
    try {
      const value = await getTaxonomy(tagLibraryID, fetch, request.signal);
      if (!destroyed && taxonomyController === request) taxonomy = value;
    } catch {
      if (!destroyed && taxonomyController === request) taxonomyMessage = 'Tag choices could not be loaded. Try again.';
    } finally {
      clearTimeout(timeout);
      if (!destroyed && taxonomyController === request) taxonomyLoading = false;
    }
  }
  function edit(): BulkAnalysisEdit {
    if (field !== 'tag' && action === 'replace' && !draft.trim()) throw new Error('Enter a correction or choose Hide this field.');
    if (field === 'tag') {
      const node = taxonomy?.nodes.find((candidate) => candidate.id === tagNodeID);
      if (!node) throw new Error('Choose a tag from the current library taxonomy.');
      return { field: 'tag', mode: action === 'restore' ? 'restore' : 'hide', nodeID: node.id, libraryID: tagLibraryID };
    }
    if (field === 'landmarks') return { field, value: action === 'restore' ? null : action === 'hide' ? [] : draft.split('\n').map((name) => name.trim().normalize('NFC')).filter(Boolean) };
    return { field, value: action === 'restore' ? null : action === 'hide' ? '' : draft };
  }
  async function preview() {
    let operation: BulkAnalysisEdit;
    try { operation = edit(); }
    catch (error) { message = error instanceof Error ? error.message : 'Check the selected field.'; return; }
    controller?.abort(); controller = new AbortController();
    const request = controller; const timeout = setTimeout(() => request.abort(), 120_000);
    phase = 'preparing'; prepared = null; message = '';
    try {
      const items = await prepareAnalysisReviews(targets, operation, { signal: request.signal, onprogress: (items) => { if (!destroyed) prepared = items; } });
      if (!destroyed) { prepared = items; message = 'Preview complete. Only the listed ready photos will receive this correction.'; }
    } catch (error) {
      if (!destroyed) message = error instanceof Error ? error.message : 'The preview could not be prepared.';
    } finally { clearTimeout(timeout); if (!destroyed) phase = 'idle'; }
  }
  async function apply() {
    if (!prepared || busy || (!counts.ready && !counts.uncertain)) return;
    controller?.abort(); controller = new AbortController();
    stopRequested = false; phase = 'saving'; message = '';
    const deadline = Date.now() + 300_000;
    try {
      const items = await applyAnalysisReviews(prepared, csrfToken, {
        signal: controller.signal, shouldStop: () => stopRequested || Date.now() >= deadline,
        onprogress: (items) => { if (!destroyed) prepared = items; }
      });
      if (!destroyed) {
        prepared = items;
        message = items.some((item) => item.state === 'stopped') ? 'Remaining photos were not started. Accepted corrections are saved.' : 'Finished. Check any conflicts or unconfirmed requests below.';
        if (items.some((item) => item.state === 'saved' || item.state === 'uncertain')) onchanged();
      }
    } catch { if (!destroyed) { message = 'Saving stopped. Reload the preview before continuing.'; onchanged(); } }
    finally { if (!destroyed) phase = 'idle'; }
  }
  function stop() {
    stopRequested = true;
    message = 'Stopping after requests already in progress. Accepted corrections stay saved.';
  }
</script>

<dialog bind:this={dialog} class="bulk-analysis-dialog" aria-labelledby="bulk-analysis-title" oncancel={(event) => { event.preventDefault(); dismiss(); }}>
  <header><div><span class="eyebrow">Optional curation</span><h2 id="bulk-analysis-title">Review selected AI details</h2></div><button type="button" class="quiet-action" onclick={dismiss} disabled={busy} aria-label="Close selected AI details review">Close</button></header>
  <p class="scope">{targets.length} selected {targets.length === 1 ? 'photo' : 'photos'} · limit {MAX_ANALYSIS_REVIEW_ITEMS} per operation. Only this selection is included.</p>
  <p>Published AI results are usable without review. Choose one field to correct; other fields and your tags are preserved.</p>
  <div class="edit-controls">
    <label>Field<select bind:value={field} onchange={changeField} disabled={busy}><option value="caption">Description</option><option value="ocr">Visible text</option><option value="landmarks">Landmark names</option><option value="tag">AI tag or branch</option></select></label>
    <label>Action<select bind:value={action} onchange={invalidate} disabled={busy}>{#if field !== 'tag'}<option value="replace">Replace with a correction</option>{/if}<option value="hide">Hide {field === 'tag' ? 'tag and descendants' : 'this field'}</option><option value="restore">{field === 'tag' ? 'Remove this hide rule' : 'Use generated value'}</option></select></label>
  </div>
  {#if field === 'tag'}
    {#if libraries.length > 1}<label>Tag library<select bind:value={tagLibraryID} onchange={() => { invalidate(); void loadTaxonomy(); }} disabled={busy}>{#each libraries as libraryID (libraryID)}<option value={libraryID}>{targets.find((target) => target.library_id === libraryID)?.library_label ?? 'Selected library'} · selected group</option>{/each}</select></label>{/if}
    <label>Current taxonomy tag<select bind:value={tagNodeID} onchange={invalidate} disabled={busy || taxonomyLoading}><option value="">{taxonomyLoading ? 'Loading tags…' : 'Choose a tag or branch'}</option>{#each tagChoices as node (node.id)}<option value={node.id}>{taxonomyDisplayPath(node, taxonomy?.nodes ?? [])}{node.deprecated ? ' · deprecated' : ''}</option>{/each}</select></label>
    {#if taxonomyMessage}<p role="alert">{taxonomyMessage} <button type="button" class="quiet-action" onclick={() => void loadTaxonomy()}>Try again</button></p>{/if}
    <p class="help">Hide affects currently visible AI tags in this library and keeps the hide rule for later results. Removing one rule leaves any other rules in place. Your tags always take precedence; branches follow the current taxonomy.</p>
  {:else if action === 'replace'}
    <label>{field === 'caption' ? 'Description for the selected photos' : field === 'ocr' ? 'Visible text for the selected photos' : 'Landmark names, one per line'}<textarea bind:value={draft} oninput={invalidate} rows={field === 'ocr' ? 6 : 3} disabled={busy} maxlength={field === 'caption' ? 4096 : field === 'ocr' ? 16384 : 2048}></textarea></label>
    <p class="help">The same correction is applied to each ready photo. {field === 'caption' ? 'Up to 2,048 characters.' : field === 'ocr' ? 'Up to 8,192 characters; keep the original script.' : 'Up to eight names, each up to 128 characters.'}</p>
  {/if}
  {#if field !== 'tag'}<p class="help">{action === 'restore' ? 'This removes existing human overrides for this field. Current and future generated values will be used.' : 'This replaces existing human overrides for this field and remains in effect after new model results arrive.'} Landmark corrections do not change camera location.</p>{/if}
  <div class="actions"><button type="button" class="secondary-action" onclick={() => void preview()} disabled={busy || (field === 'tag' && !tagNodeID)}>{prepared ? 'Reload preview' : 'Preview changes'}</button>{#if prepared && (counts.ready || counts.uncertain)}<button type="button" class="primary-action" onclick={() => void apply()} disabled={busy}>{counts.uncertain ? `Retry ${counts.uncertain} unconfirmed${counts.ready ? ` and save ${counts.ready}` : ''}` : `Apply to ${counts.ready} ${counts.ready === 1 ? 'photo' : 'photos'}`}</button>{/if}{#if phase === 'saving'}<button type="button" class="secondary-action" onclick={stop} disabled={stopRequested}>Stop remaining</button>{/if}</div>
  {#if busy}<p role="status">{phase === 'preparing' ? 'Checking current access and corrections…' : 'Saving corrections… Keep this window open. Completed corrections are retained if the app closes.'}</p>{/if}
  {#if message}<p role="status" class="feedback">{message}</p>{/if}
  {#if prepared}
    <section aria-label="Correction preview and results" class="results"><h3>Selection results</h3><p role="status">{counts.ready} ready · {counts.saved} saved · {counts.unchanged} unchanged · {counts.unavailable} unavailable{#if counts.conflict} · {counts.conflict} {counts.conflict === 1 ? 'conflict' : 'conflicts'}{/if}{#if counts.uncertain} · {counts.uncertain} unconfirmed{/if}{#if counts.stopped} · {counts.stopped} not started{/if}</p>
      {#if counts.conflict}<p>Conflicts were left untouched. Reload the preview to inspect the newer corrections before applying again.</p>{/if}
      <details><summary>Photos and individual outcomes ({prepared.length})</summary><ul>{#each prepared as item (item.target.asset_id)}<li><div><strong>{item.target.label}</strong><span class="outcome">{item.state}</span></div>{#if item.previous}<p class="previous">Current at preview: {item.previous}</p>{/if}<p>{item.message}</p></li>{/each}</ul></details>
    </section>
  {/if}
  <footer><button type="button" class="secondary-action" onclick={dismiss} disabled={busy}>Done</button></footer>
</dialog>

<style>
  .bulk-analysis-dialog { width: min(760px, calc(100vw - 32px)); max-height: calc(100dvh - 40px); box-sizing: border-box; padding: clamp(20px, 4vw, 36px); border: 1px solid var(--line); border-radius: 18px; color: var(--ink); background: var(--paper); overflow-y: auto; overflow-x: hidden; }
  .bulk-analysis-dialog::backdrop { background: rgb(19 30 27 / 44%); }
  header, .actions, footer, li > div { display: flex; align-items: center; justify-content: space-between; gap: 16px; flex-wrap: wrap; }
  header { align-items: flex-start; margin-bottom: 22px; }
  h2 { margin: 8px 0 0; font: 500 clamp(24px, 5vw, 32px) / 1.2 var(--font-display, Georgia, serif); }
  h3 { margin: 0 0 12px; font-size: 18px; }
  p { font-size: 15px; line-height: 1.65; overflow-wrap: anywhere; }
  .scope { font-weight: 600; }
  .help, .previous { color: var(--ink-soft); font-size: 14px; }
  .edit-controls { display: grid; grid-template-columns: 1fr 1fr; gap: 18px; margin-top: 26px; }
  label { display: grid; gap: 10px; margin: 18px 0; font-size: 14px; font-weight: 600; min-width: 0; }
  .edit-controls label { margin: 0 0 18px; }
  select, textarea { box-sizing: border-box; width: 100%; min-width: 0; min-height: 44px; padding: 11px 12px; font: inherit; font-weight: 400; color: var(--ink); border: 1px solid var(--line); border-radius: 8px; background: var(--paper); }
  textarea { resize: vertical; line-height: 1.6; }
  button, summary { min-height: 44px; }
  .actions { justify-content: flex-start; margin: 26px 0 16px; }
  .feedback, .results { padding: 18px 0; border-top: 1px solid var(--line); }
  .results ul { list-style: none; padding: 0; }
  .results li { padding: 16px 0; border-bottom: 1px solid var(--line); overflow-wrap: anywhere; }
  .results li p { margin: 8px 0 0; }
  .outcome { font-size: 13px; color: var(--ink-soft); }
  summary { cursor: pointer; padding-top: 12px; }
  footer { justify-content: flex-end; margin-top: 22px; }
  :is(button, select, textarea, summary):focus-visible { outline: 3px solid var(--accent, #406f63); outline-offset: 3px; }
  @media (max-width: 520px) { .edit-controls { grid-template-columns: 1fr; gap: 0; } .actions > button { flex: 1 1 100%; } }
</style>
