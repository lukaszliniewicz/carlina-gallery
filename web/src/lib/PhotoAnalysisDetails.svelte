<script lang="ts">
  import { onDestroy, tick, untrack } from 'svelte';
  import { APIError } from './auth';
  import { assetAnalysisError, getAssetAnalysis, putAssetAnalysisReview, type AssetAnalysis, type AssetAnalysisField, type AssetAnalysisReviewInput } from './asset-analysis';

  let { assetID, revisionID, libraryID, csrfToken, context = '', visible = true, onchanged = () => {} }: {
    assetID: string; revisionID: string; libraryID: string; csrfToken: string;
    context?: string; visible?: boolean; onchanged?: () => void;
  } = $props();
  type EditableField = 'caption' | 'ocr' | 'landmarks';
  type ReviewPatch = Partial<Pick<AssetAnalysisReviewInput, 'blocked_node_ids' | 'blocked_landmark_names' | 'caption_override' | 'text_override' | 'landmark_override'>>;
  let details = $state<AssetAnalysis | null>(null);
  let loadState = $state<'loading' | 'ready' | 'error'>('loading');
  let busy = $state(false);
  let editing = $state<EditableField | ''>('');
  let draft = $state('');
  let errorMessage = $state('');
  let message = $state('');
  let activeContext = $state('');
  let editorElement = $state<HTMLTextAreaElement>();
  let editingOrigin: HTMLButtonElement | undefined;
  let generation = 0;
  let destroyed = false;
  let controller: AbortController | undefined;
  let poll: ReturnType<typeof setTimeout> | undefined;
  let intent: { signature: string; requestKey: string } | undefined;
  const modelTags = $derived(details?.tags.filter((tag) => tag.source === 'model') ?? []);
  const hiddenLandmarks = $derived(details?.review.input.blocked_landmark_names.filter((name, index, names) => names.indexOf(name) === index) ?? []);
  const places = $derived.by(() => {
    const candidates = details?.components.landmarks?.data?.candidates;
    return Array.isArray(candidates) ? candidates.flatMap((value) => typeof value === 'object' && value !== null && 'name' in value && typeof value.name === 'string' ? [{ name: value.name, context: 'context' in value ? String(value.context) : 'uncertain' }] : []).filter((place, index, all) => all.findIndex((other) => other.name === place.name && other.context === place.context) === index) : [];
  });
  const hasPublished = $derived(Boolean(details && (Object.keys(details.components).length || modelTags.length)));

  $effect(() => {
    const key = `${assetID}\u0000${revisionID}\u0000${libraryID}\u0000${csrfToken}\u0000${context}`;
    const shown = visible;
    untrack(() => {
      if (key !== activeContext) {
        activeContext = key; generation++; controller?.abort(); clearTimeout(poll);
        details = null; loadState = 'loading'; editing = ''; editingOrigin = undefined; draft = ''; errorMessage = ''; message = ''; busy = false; intent = undefined;
        if (shown) void refresh();
      } else if (shown && !editing && !busy) void refresh(true);
      else if (!shown) clearTimeout(poll);
    });
  });
  onDestroy(() => { destroyed = true; generation++; controller?.abort(); clearTimeout(poll); });

  function current(token: number, key: string) { return !destroyed && generation === token && activeContext === key; }
  function schedule() {
    clearTimeout(poll);
    if (!destroyed && visible && !busy && !editing) poll = setTimeout(() => { if (!document.hidden) void refresh(true); else schedule(); }, 10_000);
  }
  async function refresh(quiet = false, force = false): Promise<AssetAnalysis | null> {
    if (destroyed || (busy && !force) || (editing && !force)) return null;
    clearTimeout(poll); controller?.abort(); const next = new AbortController(); controller = next;
    const token = ++generation, key = activeContext; const timeout = setTimeout(() => next.abort(), 20_000);
    if (!quiet) loadState = 'loading';
    try {
      const value = await getAssetAnalysis(assetID, revisionID, fetch, next.signal);
      if (!current(token, key)) return null;
      if (value.library_id !== libraryID) throw new Error('Photo scope changed.');
      details = value; loadState = 'ready'; if (!quiet) errorMessage = '';
      return value;
    } catch (error) {
      if (current(token, key)) { details = null; loadState = 'error'; errorMessage = assetAnalysisError(error); }
      return null;
    } finally { clearTimeout(timeout); if (current(token, key)) schedule(); }
  }
  function fieldText(field: 'caption' | 'ocr'): string {
    const entry = details?.components[field]; return entry?.status === 'ok' && typeof entry.data?.text === 'string' ? entry.data.text : '';
  }
  function attribution(field: AssetAnalysisField): string {
    if (details?.components[field]?.source === 'user') return 'Human correction';
    const origin = details?.provenance[field];
    if (!origin) return 'AI-generated · unreviewed';
    const date = new Date(origin.published_at).toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' });
    return `${origin.model} · ${date} · unreviewed`;
  }
  async function beginEdit(field: EditableField, trigger: HTMLButtonElement) {
    if (!details?.can_review || busy) return;
    clearTimeout(poll); editingOrigin = trigger; editing = field; errorMessage = ''; message = '';
    draft = field === 'landmarks' ? places.map((place) => place.name).join('\n') : fieldText(field);
    await tick();
    if (!destroyed && editing === field && visible) editorElement?.focus();
  }
  async function closeEditor() {
    editing = ''; draft = '';
    await tick();
    if (!destroyed && visible && editingOrigin?.isConnected) editingOrigin.focus();
    editingOrigin = undefined;
  }
  function cancelEdit() { void closeEditor(); errorMessage = ''; schedule(); }
  function snapshot(input: AssetAnalysisReviewInput) {
    return JSON.stringify({ blocked_node_ids: [...input.blocked_node_ids].sort(), blocked_landmark_names: [...input.blocked_landmark_names].sort(), caption_override: input.caption_override, text_override: input.text_override, landmark_override: input.landmark_override });
  }
  async function save(patch: ReviewPatch) {
    if (!details?.can_review || busy) return;
    const input = { ...details.review.input, ...patch, asset_id: assetID, revision_id: revisionID, expected_generation: details.review.generation, request_key: '' };
    if (input.blocked_node_ids.length > 64 || input.blocked_landmark_names.length > 64) { errorMessage = 'A photo can have up to 64 hidden tags and 64 hidden landmark names.'; return; }
    const signature = JSON.stringify(input);
    if (intent?.signature !== signature) intent = { signature, requestKey: crypto.randomUUID() };
    input.request_key = intent.requestKey;
    clearTimeout(poll); controller?.abort(); const next = new AbortController(); controller = next;
    const token = ++generation, key = activeContext; const timeout = setTimeout(() => next.abort(), 20_000);
    busy = true; errorMessage = ''; message = '';
    let failure: unknown;
    try { await putAssetAnalysisReview(input, csrfToken, fetch, next.signal); }
    catch (error) { failure = error; }
    finally { clearTimeout(timeout); }
    if (!current(token, key)) return;
    // A lost response may follow a committed write. Read the head before allowing
    // another edit, and recognize the exact desired snapshot without replaying it.
    const updated = await refresh(false, true);
    if (destroyed || activeContext !== key) return;
    busy = false;
    if (updated && (!failure || snapshot(updated.review.input) === snapshot(input))) {
      void closeEditor(); intent = undefined;
      message = 'Correction saved. Browsing and search use it immediately.';
      schedule(); onchanged();
    } else if (failure) {
      if (failure instanceof APIError && [401, 403, 404].includes(failure.status)) editing = '';
      errorMessage = assetAnalysisError(failure, 'save');
    }
    schedule();
  }
  function saveDraft(event: SubmitEvent) {
    event.preventDefault();
    if (editing === 'caption' || editing === 'ocr') {
      const limit = editing === 'caption' ? 2048 : 8192;
      if (Array.from(draft).length > limit) { errorMessage = `Use up to ${limit.toLocaleString()} characters.`; return; }
      void save(editing === 'caption' ? { caption_override: draft } : { text_override: draft });
    } else if (editing === 'landmarks') {
      const names = draft.split('\n').map((value) => value.trim().normalize('NFC')).filter(Boolean);
      if (names.length > 8 || names.some((name) => Array.from(name).length > 128)) { errorMessage = 'Use up to eight landmark names, each up to 128 characters.'; return; }
      void save({ landmark_override: names });
    }
  }
  function hideTag(nodeID: string) { if (details) void save({ blocked_node_ids: [...new Set([...details.review.input.blocked_node_ids, nodeID])] }); }
  function hideLandmark(name: string) { if (details) void save({ blocked_landmark_names: [...new Set([...details.review.input.blocked_landmark_names, name])] }); }
</script>

{#snippet fieldEditor()}
<form class="analysis-editor" onsubmit={saveDraft}><label>{editing === 'caption' ? 'Description correction' : editing === 'ocr' ? 'Visible text correction' : 'Landmark names, one per line'}<textarea bind:this={editorElement} bind:value={draft} rows={editing === 'ocr' ? 8 : 4} maxlength={editing === 'caption' ? 4096 : editing === 'ocr' ? 16384 : 2048} disabled={busy}></textarea></label><p>{editing === 'landmarks' ? 'Up to eight names. Leave empty to hide generated names.' : editing === 'ocr' ? 'Keep the original script. Leave empty to hide this field.' : 'Up to 2,048 characters. Leave empty to hide this field.'}</p><div class="field-actions"><button type="submit" class="primary-action" disabled={busy}>{busy ? 'Saving…' : 'Save correction'}</button><button type="button" class="quiet-action" onclick={cancelEdit} disabled={busy}>Cancel</button></div></form>
{/snippet}

<section class="photo-analysis" aria-label="AI photo details">
  <header><div><h3>AI details</h3><p>Published results are searchable immediately. Corrections are optional.</p></div><button type="button" class="quiet-action" onclick={() => void refresh(false, true)} disabled={busy || Boolean(editing)}>Refresh</button></header>
  {#if loadState === 'loading' && !details}<p role="status">Loading photo details…</p>{/if}
  {#if errorMessage}<p role="alert" class="analysis-error">{errorMessage}</p>{/if}
  {#if message}<p role="status" class="analysis-message">{message}</p>{/if}
  {#if details}
    {#if !hasPublished}<p>No published AI details for this photo yet.</p>{/if}
    {#if details.components.caption || details.can_review}
      <section class="analysis-field"><h4>Description</h4>
        {#if fieldText('caption')}<p class="analysis-caption">{fieldText('caption')}</p>
        {:else if details.components.caption?.status === 'suppressed'}<p>Hidden by a human correction.</p>
        {:else if details.components.caption?.status === 'not_assessed'}<p>Description not assessed.</p>
        {:else if details.components.caption}<p>Description unavailable.</p>{/if}
        {#if details.components.caption}<small>{attribution('caption')}</small>{/if}
        {#if details.can_review}<div class="field-actions"><button type="button" class="quiet-action" onclick={(event) => void beginEdit('caption', event.currentTarget)} disabled={busy || Boolean(editing)}>Edit description</button>{#if fieldText('caption')}<button type="button" class="quiet-action" onclick={() => void save({ caption_override: '' })} disabled={busy || Boolean(editing)}>Hide description</button>{/if}{#if details.review.input.caption_override !== null}<button type="button" class="quiet-action" onclick={() => void save({ caption_override: null })} disabled={busy || Boolean(editing)}>Use generated description</button>{/if}</div>{/if}
        {#if editing === 'caption'}{@render fieldEditor()}{/if}
      </section>
    {/if}
    {#if details.components.tags || modelTags.length}<section class="analysis-field"><h4>AI tags</h4>
      {#if modelTags.length}<ul class="analysis-tags">{#each modelTags as tag (tag.node_id)}<li><span>{tag.label}{tag.deprecated ? ' · deprecated' : ''}</span>{#if details.can_review}<button type="button" class="quiet-action" aria-label={`Hide AI tag ${tag.label}`} onclick={() => hideTag(tag.node_id)} disabled={busy || Boolean(editing)}>Hide</button>{/if}</li>{/each}</ul>{:else}<p>No additional AI tags.</p>{/if}
      <small>{attribution('tags')}. Your tags take precedence.</small>
    </section>{/if}
    {#if details.components.ocr || details.can_review}<section class="analysis-field"><details><summary>Visible text{#if details.components.ocr?.data?.truncated === true} · truncated{/if}</summary>
      {#if fieldText('ocr')}<p class="analysis-transcription">{fieldText('ocr')}</p>{:else if details.components.ocr?.status === 'suppressed'}<p>Hidden by a human correction.</p>{:else if details.components.ocr?.data?.assessment === 'none_detected'}<p>No text detected at the analyzed preview size.</p>{:else if details.components.ocr?.data?.assessment === 'unreadable'}<p>Text was detected but could not be read.</p>{:else if details.components.ocr}<p>Transcription unavailable.</p>{:else}<p>No transcription published yet.</p>{/if}
      {#if details.components.ocr}<small>{attribution('ocr')}</small>{/if}
      {#if details.can_review}<div class="field-actions"><button type="button" class="quiet-action" onclick={(event) => void beginEdit('ocr', event.currentTarget)} disabled={busy || Boolean(editing)}>Edit visible text</button>{#if fieldText('ocr')}<button type="button" class="quiet-action" onclick={() => void save({ text_override: '' })} disabled={busy || Boolean(editing)}>Hide visible text</button>{/if}{#if details.review.input.text_override !== null}<button type="button" class="quiet-action" onclick={() => void save({ text_override: null })} disabled={busy || Boolean(editing)}>Use generated text</button>{/if}</div>{/if}
      {#if editing === 'ocr'}{@render fieldEditor()}{/if}
    </details></section>{/if}
    {#if details.components.landmarks || details.can_review}<section class="analysis-field"><h4>Landmark suggestions</h4>
      {#if places.length}<ul class="analysis-landmarks">{#each places as place (`${place.name}\u0000${place.context}`)}<li><span>{place.name}{place.context === 'depiction' ? ' · depicted within the image' : place.context === 'uncertain' ? ' · uncertain' : ''}</span>{#if details.can_review}<button type="button" class="quiet-action" aria-label={`Hide landmark ${place.name}`} onclick={() => hideLandmark(place.name)} disabled={busy || Boolean(editing)}>Hide</button>{/if}</li>{/each}</ul>{:else if details.components.landmarks?.status === 'ok'}<p>No landmark names.</p>{:else if details.components.landmarks}<p>Landmark suggestions unavailable.</p>{/if}
      {#if details.components.landmarks}<small>{attribution('landmarks')}</small>{/if}
      <p class="analysis-note">These names describe what is depicted. They do not change the photo’s map location.</p>
      {#if details.can_review}<div class="field-actions"><button type="button" class="quiet-action" onclick={(event) => void beginEdit('landmarks', event.currentTarget)} disabled={busy || Boolean(editing)}>Edit landmark names</button>{#if details.review.input.landmark_override !== null}<button type="button" class="quiet-action" onclick={() => void save({ landmark_override: null })} disabled={busy || Boolean(editing)}>Use generated landmarks</button>{/if}</div>{/if}
      {#if editing === 'landmarks'}{@render fieldEditor()}{/if}
    </section>{/if}

    {#if details.can_review && (details.blocked_tags.length || hiddenLandmarks.length)}<details class="analysis-hidden"><summary>Hidden suggestions</summary><ul>{#each details.blocked_tags as tag (tag.node_id)}<li><span>{tag.label}</span><button type="button" class="quiet-action" onclick={() => void save({ blocked_node_ids: details!.review.input.blocked_node_ids.filter((id) => id !== tag.node_id) })} disabled={busy || Boolean(editing)}>Restore tag</button></li>{/each}{#each hiddenLandmarks as name (name)}<li><span>{name}</span><button type="button" class="quiet-action" onclick={() => void save({ blocked_landmark_names: details!.review.input.blocked_landmark_names.filter((value) => value !== name) })} disabled={busy || Boolean(editing)}>Restore landmark</button></li>{/each}</ul></details>{/if}
  {/if}
</section>

<style>
  .photo-analysis { display: grid; gap: 24px; padding: 24px 0; border-block: 1px solid var(--line); }
  header { display: flex; align-items: start; justify-content: space-between; gap: 16px; }
  header > div, .analysis-field { display: grid; gap: 12px; min-width: 0; }
  h3 { margin: 0; color: var(--ink); font: 500 23px/1.3 var(--font-display, Georgia, serif); }
  h4 { margin: 0; color: var(--ink); font-size: 14px; font-weight: 600; }
  p { margin: 0; color: var(--ink-soft); font-size: 13px; line-height: 1.8; overflow-wrap: anywhere; }
  small, .analysis-note { color: var(--ink-soft); font-size: 12px; line-height: 1.8; overflow-wrap: anywhere; }
  .analysis-caption { color: var(--ink); font-size: 16px; }
  .analysis-transcription { padding: 16px 0; white-space: pre-wrap; color: var(--ink); }
  .analysis-tags, .analysis-landmarks, .analysis-hidden ul { display: grid; gap: 12px; margin: 0; padding: 0; list-style: none; }
  .analysis-tags { display: flex; flex-wrap: wrap; }
  li { display: flex; align-items: center; justify-content: space-between; gap: 12px; color: var(--ink); font-size: 13px; overflow-wrap: anywhere; }
  .analysis-tags li > span, .analysis-landmarks li > span, .analysis-hidden li > span { flex: 1; min-width: 0; overflow: visible; color: var(--ink); font-size: 14px; line-height: 1.6; white-space: normal; }
  .analysis-tags li > button, .analysis-landmarks li > button, .analysis-hidden li > button { flex-shrink: 0; white-space: nowrap; }
  .analysis-tags li { padding-left: 12px; border: 1px solid var(--line); border-radius: 6px; }
  button { min-height: 44px; padding: 10px 12px; font-size: 12px; }
  .field-actions { display: flex; flex-wrap: wrap; align-items: center; gap: 10px; }
  summary { min-height: 44px; cursor: pointer; color: var(--ink); font-size: 14px; font-weight: 500; line-height: 1.8; }
  .analysis-editor { display: grid; gap: 16px; padding: 22px 0; border-block: 1px solid var(--line); }
  label { display: grid; gap: 12px; color: var(--ink); font-size: 13px; }
  textarea { box-sizing: border-box; width: 100%; min-width: 0; resize: vertical; padding: 12px; border: 1px solid var(--line-strong); border-radius: 6px; background: var(--paper-raised); color: var(--ink); font: inherit; line-height: 1.8; }
  button:focus-visible, textarea:focus-visible, summary:focus-visible { outline: 2px solid var(--purple); outline-offset: 3px; }
  .analysis-hidden ul { margin-top: 16px; }
  .analysis-error { color: var(--danger, #8f433c); }
  .analysis-message { color: var(--green); }
</style>
