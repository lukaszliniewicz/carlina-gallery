<script lang="ts">
  import { onDestroy, onMount, untrack } from 'svelte';
  import { APIError, type AuthenticatedSession } from './auth';
  import { derivativeURL, getTimeline, requestDerivatives, type TimelineItem } from './gallery';
  import { analysisLandmarks, analysisOCRStatus, analysisTags, analysisText, cancelAnalysisRun, createAnalysisRun, getAnalysisEligibility, getAnalysisManifest, getAnalysisOptions, getAnalysisResults, getAnalysisRun, listAnalysisRuns, searchAnalysisRun, type AnalysisManifest, type AnalysisOptions, type AnalysisRecipe, type AnalysisResult, type AnalysisRun, type AnalysisSearch, type MediaResolution } from './visual-analysis';

  let { auth, refreshKey = 0 }: { auth: AuthenticatedSession; refreshKey?: number } = $props();
  const libraries = $derived(auth.memberships.filter((m) => m.role === 'owner' || m.role === 'manager'));
  let libraryID = $state('');
  let options = $state<AnalysisOptions | null>(null);
  let photos = $state<TimelineItem[]>([]);
  let photoCursor = $state('');
  let selected = $state<string[]>([]);
  let eligibleIDs = $state<string[]>([]);
  let eligibilityState = $state<'loading' | 'ready' | 'unavailable'>('loading');
  let eligibilityGeneration = 0;
  let eligibilityController: AbortController | undefined;
  let permittedSources = $state<string[]>([]);
  let providerKey = $state('');
  const models = [
    { id: 'gemini-3.8-flash', label: 'Gemini 3.8 Flash · Default' },
    { id: 'gemini-3.5-flash-lite', label: 'Gemini 3.5 Flash-Lite' }
  ];
  let modelChoice = $state('gemini-3.8-flash');
  let customModelID = $state('');
  const modelID = $derived(modelChoice === 'custom' ? customModelID : modelChoice);
  let recipe = $state<AnalysisRecipe>('catalogue');
  let resolution = $state<MediaResolution>('high');
  let instructions = $state('');
  let fields = $state(['tags', 'caption', 'ocr', 'landmarks']);
  let allowManaged = $state(true);
  let approved = $state(false);
  let runs = $state<AnalysisRun[]>([]);
  let current = $state<AnalysisRun | null>(null);
  let results = $state<AnalysisResult[]>([]);
  let manifest = $state<AnalysisManifest | null>(null);
  let nextResultCursor = $state('');
  let currentResultCursor = $state('');
  let searchQuery = $state('');
  let searchedQuery = $state('');
  let searchPage = $state<AnalysisSearch | null>(null);
  let pending = $state('');
  let errorMessage = $state('');
  let message = $state('');
  let controller: AbortController | undefined;
  let generation = 0;
  let destroyed = false;
  let poll: ReturnType<typeof setInterval> | undefined;
  let refreshing = false;
  let resultGeneration = 0;
  let createIntent: { signature: string; requestKey: string } | undefined;
  const missing = $derived(photos.filter((p) => selected.includes(p.asset_id) && !p.derivatives.some((d) => d.recipe === recipe && d.format === 'jpeg')).length);
  const active = $derived(current?.run.state === 'active');
  const eligibleSet = $derived(new Set(eligibleIDs));
  const selectablePhotos = $derived(photos.filter((photo) => eligibleSet.has(photo.asset_id)));

  $effect(() => { if (!libraries.some((value) => value.library_id === libraryID)) libraryID = libraries[0]?.library_id ?? ''; });
  $effect(() => {
    const id = libraryID; void refreshKey; void auth.user.id; void auth.session.id; void auth.csrf_token;
    void auth.memberships.map((value) => `${value.library_id}:${value.role}:${value.revision}`).join('|');
    untrack(() => {
      if (id) { void load(id); return; }
      generation++; controller?.abort(); options = null; photos = []; photoCursor = ''; selected = []; current = null; results = []; runs = []; manifest = null; approved = false;
    });
  });
  $effect(() => {
    const id = libraryID; const ids = photos.map((photo) => photo.asset_id); const sources = [...permittedSources]; const managed = allowManaged; const ready = Boolean(options); const csrf = auth.csrf_token;
    untrack(() => { void refreshEligibility(id, ready ? ids : [], sources, managed, csrf); });
  });
  $effect(() => {
    // Approval belongs to the exact destination, selection and requested output.
    void [libraryID, providerKey, modelID, recipe, resolution, instructions, allowManaged];
    void selected.join(','); void permittedSources.join(','); void fields.join(',');
    untrack(() => { approved = false; });
  });
  onMount(() => { poll = setInterval(() => { if (current?.run.state === 'active' && !pending) void refreshRun(); }, 3000); });
  onDestroy(() => { destroyed = true; eligibilityGeneration++; eligibilityController?.abort(); controller?.abort(); if (poll) clearInterval(poll); });

  async function refreshEligibility(id: string, ids: string[], sources: string[], managed: boolean, csrf: string) {
    eligibilityController?.abort();
    const token = ++eligibilityGeneration;
    const requestController = new AbortController(); eligibilityController = requestController;
    eligibleIDs = []; eligibilityState = 'loading';
    if (!id || !ids.length) { eligibilityState = 'ready'; return; }
    const deadline = setTimeout(() => requestController.abort(), 20_000);
    const permitted: string[] = [];
    try {
      for (let offset = 0; offset < ids.length; offset += 100) {
        permitted.push(...await getAnalysisEligibility(id, { asset_ids: ids.slice(offset, offset + 100), source_binding_ids: sources, allow_managed: managed }, csrf, fetch, requestController.signal));
        if (destroyed || token !== eligibilityGeneration || libraryID !== id) return;
      }
      eligibleIDs = permitted; eligibilityState = 'ready';
      const available = new Set(permitted); const retained = selected.filter((value) => available.has(value));
      if (retained.length !== selected.length) { selected = retained; approved = false; message = 'Photos outside the selected sources or AI folder rules were removed from this selection.'; }
    } catch {
      if (!destroyed && token === eligibilityGeneration && libraryID === id) { eligibleIDs = []; eligibilityState = 'unavailable'; approved = false; }
    } finally { clearTimeout(deadline); }
  }

  function describe(error: unknown): string {
    return error instanceof APIError || error instanceof Error ? error.message : 'The analysis request could not be completed.';
  }
  function isCurrent(token: number, id: string): boolean {
    return !destroyed && token === generation && id === libraryID;
  }
  async function load(id: string) {
    controller?.abort(); controller = new AbortController(); const token = ++generation;
    pending = 'load'; errorMessage = ''; message = ''; current = null; results = []; manifest = null; selected = []; permittedSources = []; approved = false; options = null; photos = []; photoCursor = '';
    resultGeneration++;
    searchPage = null; searchQuery = ''; searchedQuery = '';
    try {
      const [nextOptions, page, history] = await Promise.allSettled([getAnalysisOptions(id, fetch, controller.signal), getTimeline({ libraryIDs: [id], limit: 100 }, fetch, controller.signal), listAnalysisRuns(id, fetch, controller.signal)]);
      if (destroyed || token !== generation) return;
      const errors: string[] = [];
      if (nextOptions.status === 'fulfilled') {
        options = nextOptions.value;
        if (!options.providers.some((p) => p.provider_key === providerKey)) providerKey = options.providers[0]?.provider_key ?? '';
        const defaultModel = nextOptions.value.default_model;
        modelChoice = models.some((model) => model.id === defaultModel) ? defaultModel : 'custom';
        customModelID = defaultModel;
      } else { options = null; errors.push(describe(nextOptions.reason)); }
      if (page.status === 'fulfilled') { photos = page.value.items; photoCursor = page.value.next_cursor ?? ''; }
      else { photos = []; photoCursor = ''; errors.push(describe(page.reason)); }
      if (history.status === 'fulfilled') runs = history.value;
      else { runs = []; errors.push(describe(history.reason)); }
      errorMessage = [...new Set(errors)].join(' ');
    } catch (error) { if (!destroyed && token === generation) { options = null; photos = []; runs = []; errorMessage = describe(error); } }
    finally { if (!destroyed && token === generation) pending = ''; }
  }
  async function morePhotos() {
    if (!photoCursor || pending) return;
    const id = libraryID; const token = generation; pending = 'photos'; errorMessage = '';
    try {
      const page = await getTimeline({ libraryIDs: [id], limit: 100, cursor: photoCursor }, fetch, controller?.signal);
      if (!isCurrent(token, id)) return;
      const seen = new Set(photos.map((p) => p.asset_id));
      photos = [...photos, ...page.items.filter((p) => !seen.has(p.asset_id))];
      photoCursor = page.next_cursor ?? '';
    } catch (error) { if (isCurrent(token, id)) errorMessage = describe(error); }
    finally { if (isCurrent(token, id)) pending = ''; }
  }
  function toggle(id: string, checked: boolean) { if (eligibilityState !== 'ready' || !eligibleSet.has(id)) return; selected = checked ? [...selected, id] : selected.filter((v) => v !== id); approved = false; }
  function preview(photo: TimelineItem): string | null { const d = photo.derivatives.find((v) => v.recipe === 'micro' && v.format === 'jpeg') ?? photo.derivatives.find((v) => v.format === 'jpeg'); return d ? derivativeURL(d.id) : null; }
  async function prepare() {
    if (pending) return;
    pending = 'prepare'; errorMessage = ''; message = ''; const id = libraryID; const token = generation;
    try {
      const needed = photos.filter((p) => selected.includes(p.asset_id) && !p.derivatives.some((d) => d.recipe === recipe && d.format === 'jpeg'));
      for (const photo of needed) {
        if (!isCurrent(token, id)) return;
        await requestDerivatives(photo.asset_id, recipe, ['jpeg'], auth.csrf_token, fetch, { signal: controller?.signal });
      }
      const page = await getTimeline({ libraryIDs: [id], limit: 100 }, fetch, controller?.signal);
      if (!isCurrent(token, id)) return;
      const refreshed = new Map(page.items.map((p) => [p.asset_id, p])); photos = photos.map((p) => refreshed.get(p.asset_id) ?? p);
      message = 'Preview preparation was requested. Refresh this section when processing finishes.';
    } catch (error) { if (isCurrent(token, id)) errorMessage = describe(error); }
    finally { if (isCurrent(token, id)) pending = ''; }
  }
  async function start(event: SubmitEvent) {
    event.preventDefault(); if (pending || eligibilityState !== 'ready' || !selected.every((id) => eligibleSet.has(id)) || !approved || !selected.length || !fields.length || missing) return;
    pending = 'create'; errorMessage = ''; message = ''; const id = libraryID; const token = generation;
    const input = { asset_ids: [...selected], provider_key: providerKey, model_id: modelID, recipe, media_resolution: resolution, max_output_tokens: 4096, components: [...fields], approve_external_processing: approved, allow_managed: allowManaged, source_binding_ids: [...permittedSources], instructions };
    const signature = JSON.stringify({ library_id: id, ...input });
    if (createIntent?.signature !== signature) createIntent = { signature, requestKey: crypto.randomUUID() };
    try {
      // Retain the key after a lost response; retrying cannot create a second paid run.
      const run = await createAnalysisRun(id, { ...input, request_key: createIntent.requestKey }, auth.csrf_token);
      createIntent = undefined;
      if (!isCurrent(token, id)) return;
      runs = [run, ...runs.filter((v) => v.run.run_id !== run.run.run_id)].slice(0, 20); approved = false;
      await showRun(run);
    } catch (error) { if (isCurrent(token, id)) errorMessage = describe(error); }
    finally { if (isCurrent(token, id)) pending = ''; }
  }
  async function showRun(run: AnalysisRun) {
    current = run; results = []; manifest = null; nextResultCursor = ''; currentResultCursor = '';
    searchPage = null; searchQuery = ''; searchedQuery = '';
    const id = libraryID; const token = generation; const runID = run.run.run_id; const pageToken = ++resultGeneration;
    try {
      const [page, definitions] = await Promise.all([getAnalysisResults(id, runID, '', fetch, controller?.signal), getAnalysisManifest(id, runID, fetch, controller?.signal)]);
      if (!isCurrent(token, id) || current?.run.run_id !== runID || pageToken !== resultGeneration) return;
      results = page.items; nextResultCursor = page.next_cursor ?? ''; manifest = definitions;
    } catch (error) { if (isCurrent(token, id) && current?.run.run_id === runID) errorMessage = describe(error); }
  }
  async function refreshRun() {
    if (!current || destroyed || refreshing) return;
    const id = libraryID; const token = generation; const runID = current.run.run_id; const pageToken = resultGeneration;
    refreshing = true;
    try {
      const run = await getAnalysisRun(id, runID, fetch, controller?.signal); if (!isCurrent(token, id) || current?.run.run_id !== runID) return;
      current = run; runs = runs.map((v) => v.run.run_id === runID ? run : v);
      if (!currentResultCursor) {
        const page = await getAnalysisResults(id, runID, '', fetch, controller?.signal);
        if (!isCurrent(token, id) || current?.run.run_id !== runID || pageToken !== resultGeneration) return;
        results = page.items; nextResultCursor = page.next_cursor ?? '';
      }
    } catch (error) { if (isCurrent(token, id) && current?.run.run_id === runID) errorMessage = describe(error); }
    finally { refreshing = false; }
  }
  async function resultPage(cursor: string) {
    if (!current || pending) return; pending = 'results'; const id = libraryID; const token = generation; const runID = current.run.run_id; const pageToken = ++resultGeneration;
    try { const page = await getAnalysisResults(id, runID, cursor, fetch, controller?.signal); if (!isCurrent(token, id) || current?.run.run_id !== runID || pageToken !== resultGeneration) return; results = page.items; currentResultCursor = cursor; nextResultCursor = page.next_cursor ?? ''; }
    catch (error) { if (isCurrent(token, id)) errorMessage = describe(error); }
    finally { if (isCurrent(token, id)) pending = ''; }
  }
  async function cancel() {
    if (!current || pending) return; pending = 'cancel'; errorMessage = '';
    const id = libraryID; const token = generation; const runID = current.run.run_id;
    try {
      const run = await cancelAnalysisRun(id, runID, auth.csrf_token);
      if (!isCurrent(token, id)) return;
      runs = runs.map((v) => v.run.run_id === runID ? run : v);
      if (current?.run.run_id === runID) current = run;
      message = 'The run was stopped. Published results remain available.'; await refreshRun();
    } catch (error) { if (isCurrent(token, id)) errorMessage = describe(error); }
    finally { if (isCurrent(token, id)) pending = ''; }
  }
  async function search(event?: SubmitEvent, cursor = '') {
    event?.preventDefault(); if (!current || pending) return;
    const id = libraryID; const token = generation; const runID = current.run.run_id;
    const query = cursor ? searchedQuery : searchQuery.trim();
    pending = 'search'; errorMessage = '';
    try {
      const page = await searchAnalysisRun(id, runID, query, cursor, fetch, controller?.signal);
      if (!isCurrent(token, id) || current?.run.run_id !== runID) return;
      searchedQuery = query; searchPage = page;
    } catch (error) { if (isCurrent(token, id) && current?.run.run_id === runID) errorMessage = describe(error); }
    finally { if (isCurrent(token, id)) pending = ''; }
  }
</script>

<section class="visual-analysis settings-card" aria-labelledby="visual-analysis-title">
  <header>
    <span class="eyebrow">Visual understanding</span>
    <h2 id="visual-analysis-title">Make the details searchable</h2>
    <p>Generate tags, descriptions, visible text and landmark suggestions with Google Cloud. Results appear as each photo finishes; reviewing them is optional.</p>
  </header>
  {#if !libraries.length}
    <p>Create a library, or ask its owner for permission to run analysis.</p>
  {:else}
    <div class="analysis-toolbar">
      <label>Library<select bind:value={libraryID} disabled={Boolean(pending)}>{#each libraries as library (library.library_id)}<option value={library.library_id}>{library.library_name}</option>{/each}</select></label>
      <button type="button" class="secondary-action" onclick={() => void load(libraryID)} disabled={Boolean(pending)}>Refresh</button>
    </div>
    {#if errorMessage}<p class="form-message error" role="alert">{errorMessage}</p>{/if}
    {#if message}<p class="form-message success" role="status">{message}</p>{/if}
    {#if options && !options.providers.length}
      <p>Connect a Google Cloud account above to enable visual analysis. Image search can use a separate CPU provider.</p>
    {:else if options}
      <form onsubmit={start}>
        <div class="analysis-pair">
          <label>Cloud account<select bind:value={providerKey} disabled={Boolean(pending)}>{#each options.providers as provider (provider.provider_key)}<option value={provider.provider_key}>{provider.display_name}</option>{/each}</select></label>
          <label>Preview size<select bind:value={recipe} onchange={() => { approved = false; }} disabled={Boolean(pending)}><option value="catalogue">Quick preview · up to 768 px</option><option value="screen">Detailed preview · up to 2,560 px</option></select></label>
        </div>
        <fieldset class="analysis-fields" disabled={Boolean(pending)}><legend>Generate</legend>{#each [['tags', 'Tags'], ['caption', 'Descriptions'], ['ocr', 'Visible text'], ['landmarks', 'Landmark suggestions']] as field (field[0])}<label><input type="checkbox" value={field[0]} bind:group={fields} />{field[1]}</label>{/each}</fieldset>
        <details><summary>Model and instructions</summary><div class="analysis-advanced">
          <div class="analysis-pair"><label>Vertex model<select bind:value={modelChoice} disabled={Boolean(pending)}>{#each models as model (model.id)}<option value={model.id}>{model.label}</option>{/each}<option value="custom">Custom model ID</option></select></label><label>Model image detail<select bind:value={resolution} disabled={Boolean(pending)}><option value="low">Low</option><option value="medium">Medium</option><option value="high">High</option></select></label></div>
          {#if modelChoice === 'custom'}<label>Custom Vertex model ID<input bind:value={customModelID} maxlength="128" required disabled={Boolean(pending)} /></label>{/if}
          <label>Additional instructions <small>Optional</small><textarea bind:value={instructions} maxlength="4096" rows="3" disabled={Boolean(pending)}></textarea></label>
          <p>A named landmark is a visual suggestion and does not change your photo’s location.</p>
        </div></details>
        <fieldset class="analysis-sources" disabled={Boolean(pending)}><legend>Photo sources</legend><label class="analysis-check"><input type="checkbox" bind:checked={allowManaged} onchange={() => { approved = false; }} />Include photos uploaded directly to Carlina</label>{#each options.sources as source (source.source_binding_id)}<label class="analysis-check"><input type="checkbox" bind:group={permittedSources} value={source.source_binding_id} onchange={() => { approved = false; }} />Include {source.display_name}</label>{/each}<p>These permissions apply to this run. Each source’s AI description folder rules further narrow the selection. The scope check reads metadata; no photos are sent.</p></fieldset>
        {#if eligibilityState === 'loading'}<p role="status" class="analysis-scope-note">Checking selected sources and AI folder rules…</p>{:else if eligibilityState === 'unavailable'}<p role="status" class="analysis-scope-note">Photo eligibility could not be checked. Refresh this section before starting analysis.</p>{:else}<p class="analysis-scope-note">{selectablePhotos.length.toLocaleString()} of {photos.length.toLocaleString()} shown photos are eligible. Excluded photos remain browsable.</p>{/if}
        <div class="analysis-selection-heading"><h3>Choose photos</h3><button type="button" class="secondary-action" onclick={() => { selected = selected.length ? [] : selectablePhotos.slice(0, options?.max_run_items ?? 1000).map((p) => p.asset_id); approved = false; }} disabled={Boolean(pending) || eligibilityState !== 'ready'}>{selected.length ? 'Clear selection' : 'Select eligible shown photos'}</button></div>
        <div class="analysis-photos">{#each photos as photo, index (photo.asset_id)}{@const src = preview(photo)}<label class:chosen={selected.includes(photo.asset_id)} class:outside-scope={eligibilityState === 'ready' && !eligibleSet.has(photo.asset_id)}><input type="checkbox" checked={selected.includes(photo.asset_id)} disabled={Boolean(pending) || eligibilityState !== 'ready' || !eligibleSet.has(photo.asset_id) || (!selected.includes(photo.asset_id) && selected.length >= (options.max_run_items ?? 1000))} onchange={(event) => toggle(photo.asset_id, event.currentTarget.checked)} />{#if src}<img src={src} alt="" loading="lazy" />{:else}<span class="analysis-placeholder">Preview pending</span>{/if}<span>Photo {index + 1}{#if eligibilityState === 'ready' && !eligibleSet.has(photo.asset_id)} · outside processing scope{/if}</span></label>{/each}</div>
        {#if photoCursor}<button type="button" class="secondary-action" onclick={morePhotos} disabled={Boolean(pending)}>More photos</button>{/if}
        <p class="analysis-selection-count">{selected.length} selected{#if missing} · {missing} need the selected preview size{/if}</p>
        {#if missing}<button type="button" class="secondary-action" onclick={prepare} disabled={Boolean(pending)}>{pending === 'prepare' ? 'Requesting previews…' : 'Prepare selected previews'}</button>{/if}
        <label class="analysis-consent"><input type="checkbox" bind:checked={approved} disabled={Boolean(pending) || eligibilityState !== 'ready' || !selected.length} /><span>Send these selected previews to Google Cloud for analysis. Google charges may apply. Originals and photo locations are excluded.</span></label>
        <button type="submit" class="primary-action" disabled={Boolean(pending) || eligibilityState !== 'ready' || !approved || !selected.length || !fields.length || !providerKey || missing > 0}>{pending === 'create' ? 'Starting…' : 'Analyze selected photos'}</button>
      </form>
    {/if}
    {#if runs.length}<div class="analysis-history"><h3>Recent runs</h3><div class="analysis-run-list">{#each runs as run (run.run.run_id)}<button type="button" class:chosen={current?.run.run_id === run.run.run_id} onclick={() => void showRun(run)}><strong>{run.run.counts.total} photos · {run.model_id}</strong><span>{run.run.state.replaceAll('_', ' ')} · {run.run.recipe === 'screen' ? 'Detailed' : 'Quick'} previews</span></button>{/each}</div></div>{/if}
    {#if current}<div class="analysis-output" aria-live="polite">
      <div class="analysis-selection-heading"><h3>{current.run.counts.succeeded + current.run.counts.partial} of {current.run.counts.total} photos published</h3>{#if active}<button type="button" class="secondary-action" onclick={cancel} disabled={Boolean(pending)}>Stop run</button>{/if}</div>
      <p>{current.run.counts.running} processing · {current.run.counts.queued} waiting · {current.run.counts.failed} failed{#if current.run.counts.partial} · {current.run.counts.partial} have partial results{/if}</p>
      {#if current.last_error_code}<p class="form-message error">Some outputs could not be completed. Published results are kept. Check the per-photo statuses or provider connection before starting another run.</p>{/if}
      {#if current.usage.observed_calls}<p class="analysis-usage">{current.usage.known_responses} responses reported token usage · {current.usage.total_tokens.toLocaleString()} reported tokens. Usage from an interrupted request may be unknown.</p>{/if}
      <form class="analysis-run-search" onsubmit={search}><label>Search this run<input type="search" bind:value={searchQuery} maxlength="256" placeholder="A tag, description or visible text" disabled={Boolean(pending)} /></label><button type="submit" class="secondary-action" disabled={Boolean(pending) || !searchQuery.trim()}>Search</button>{#if searchPage}<button type="button" class="secondary-action" onclick={() => { searchPage = null; searchedQuery = ''; searchQuery = ''; }} disabled={Boolean(pending)}>Clear search</button>{/if}</form>
      {#if searchPage}<div class="analysis-search-results"><p>{searchPage.hits.length ? `Matches for “${searchedQuery}”` : `No published matches for “${searchedQuery}”.`}</p>{#each searchPage.hits as hit (hit.item_id)}<p class="analysis-search-snippet">{hit.snippet}</p>{/each}{#if searchPage.next_cursor}<button type="button" class="secondary-action" onclick={() => void search(undefined, searchPage?.next_cursor)} disabled={Boolean(pending)}>More matches</button>{/if}</div>{/if}
      <div class="analysis-results">{#each results as result, index (result.item_id)}{@const tags = analysisTags(result, manifest)}{@const landmarks = analysisLandmarks(result)}{@const photo = photos.find((p) => p.asset_id === result.asset_id)}{@const src = photo ? preview(photo) : null}<article>
        <div class="analysis-result-heading">{#if src}<img src={src} alt={`Preview for result ${index + 1}`} loading="lazy" />{/if}<div><h4>Result {index + 1}</h4><p class="analysis-provenance">{Object.values(result.components).some((c) => c.source === 'user') ? 'Includes human corrections' : 'Generated result'} · {current.model_id}</p></div></div>
        {#if tags.length}<p class="analysis-tags">{tags.join(' · ')}</p>{/if}
        {#if analysisText(result, 'caption')}<p class="analysis-caption">{analysisText(result, 'caption')}</p>{/if}
        {#if analysisOCRStatus(result)}<details><summary>Visible text · {analysisOCRStatus(result)}</summary>{#if analysisText(result, 'ocr')}<p class="analysis-transcription">{analysisText(result, 'ocr')}</p>{/if}</details>{/if}
        {#if landmarks.length}<p>Landmark suggestions: {landmarks.join(' · ')}</p>{/if}
        {#each Object.entries(result.components).filter(([, value]) => value.status === 'failed') as [name] (name)}<p class="analysis-failure">{name === 'ocr' ? 'Visible text' : name}: unavailable</p>{/each}
      </article>{/each}</div>
      <div class="analysis-toolbar">{#if currentResultCursor}<button type="button" class="secondary-action" onclick={() => void resultPage('')} disabled={Boolean(pending)}>Newest results</button>{/if}{#if nextResultCursor}<button type="button" class="secondary-action" onclick={() => void resultPage(nextResultCursor)} disabled={Boolean(pending)}>Next results</button>{/if}</div>
    </div>{/if}
  {/if}
</section>

<style>
  .analysis-sources { display: grid; gap: 18px; min-width: 0; margin: 0; padding: 22px 0; border: 0; border-block: 1px solid var(--line); }
  .analysis-sources legend { padding-bottom: 12px; color: var(--ink); font-size: 14px; font-weight: 600; }
  .analysis-sources p, .analysis-scope-note { margin: 0; max-width: 76ch; color: var(--ink-soft); font-size: 13px; line-height: 1.8; }
  .analysis-photos label.outside-scope { opacity: 0.6; }
  .visual-analysis { display: grid; gap: 30px; max-width: 860px; padding: clamp(24px, 4vw, 40px); margin-top: 32px; box-shadow: none; background: var(--paper-raised); }
  header { display: grid; gap: 14px; } h2 { margin: 0; font: 400 clamp(27px, 4vw, 34px)/1.25 Georgia, 'Times New Roman', serif; } h3 { margin: 0; font-size: 16px; font-weight: 600; }
  p { margin: 0; color: var(--ink-soft); line-height: 1.8; font-size: 14px; } form, .analysis-advanced, .analysis-output, .analysis-history { display: grid; gap: 22px; }
  label { display: grid; gap: 9px; font-size: 13px; font-weight: 600; } select, input:not([type='checkbox']), textarea { box-sizing: border-box; width: 100%; min-width: 0; min-height: 44px; padding: 10px 12px; border: 1px solid var(--line); border-radius: 7px; background: var(--paper); color: var(--ink); font: inherit; } textarea { min-height: 112px; resize: vertical; } small { color: var(--ink-soft); font-weight: 400; }
  input:focus-visible, select:focus-visible, textarea:focus-visible, summary:focus-visible { outline: 2px solid var(--purple); outline-offset: 3px; }
  .analysis-pair { display: grid; grid-template-columns: 1fr 1fr; gap: 22px; } .analysis-toolbar, .analysis-selection-heading { display: flex; flex-wrap: wrap; gap: 16px; align-items: end; justify-content: space-between; } .analysis-toolbar > label { flex: 1; }
  .analysis-fields { border: 0; padding: 0; margin: 0; display: flex; flex-wrap: wrap; gap: 14px 24px; } legend { font-size: 13px; font-weight: 600; margin-bottom: 14px; } .analysis-fields label, .analysis-check { display: flex; gap: 9px; align-items: center; font-weight: 400; } input[type='checkbox'] { min-height: 18px; width: 18px; accent-color: var(--purple); }
  details > summary { cursor: pointer; font-size: 14px; color: var(--ink); } .analysis-advanced { margin-top: 22px; padding: 20px 0; }
  .analysis-photos { display: grid; grid-template-columns: repeat(auto-fill, minmax(110px, 1fr)); gap: 14px; } .analysis-photos label { position: relative; gap: 8px; padding: 9px; border: 1px solid var(--line); border-radius: 8px; cursor: pointer; font-size: 12px; font-weight: 400; } .analysis-photos label.chosen { border-color: var(--purple); background: var(--purple-soft); } .analysis-photos input { position: absolute; top: 13px; left: 13px; } .analysis-photos img, .analysis-placeholder { width: 100%; aspect-ratio: 4/3; object-fit: contain; background: var(--paper); } .analysis-placeholder { display: grid; place-items: center; font-size: 11px; color: var(--ink-soft); }
  .analysis-consent { display: flex; gap: 13px; align-items: start; padding: 20px; background: var(--paper); border-radius: 8px; font-weight: 400; line-height: 1.7; } .analysis-consent input { margin-top: 3px; flex-shrink: 0; }
  .analysis-run-list { display: grid; gap: 10px; } .analysis-run-list button { text-align: left; display: grid; gap: 8px; padding: 18px; background: var(--paper); border: 1px solid var(--line); border-radius: 8px; color: var(--ink); } .analysis-run-list button.chosen { border-color: var(--purple); } .analysis-run-list span, .analysis-usage { color: var(--ink-soft); font-size: 12px; }
  .analysis-results { display: grid; gap: 18px; } .analysis-results article { display: grid; gap: 13px; border-top: 1px solid var(--line); padding-top: 22px; } .analysis-caption { color: var(--ink); font-size: 16px; } .analysis-tags { color: var(--purple); font-size: 12px; } .analysis-transcription { white-space: pre-wrap; margin-top: 13px; } .analysis-failure { font-size: 12px; }
  .analysis-result-heading { display: flex; gap: 18px; align-items: center; } .analysis-result-heading img { width: 88px; height: 72px; object-fit: contain; background: var(--paper); border-radius: 5px; } h4 { margin: 0 0 7px; font-size: 14px; font-weight: 600; } .analysis-provenance { font-size: 12px; }
  .analysis-run-search { display: flex; flex-wrap: wrap; gap: 12px; align-items: end; } .analysis-run-search label { flex: 1; min-width: 180px; } .analysis-search-results { display: grid; gap: 14px; padding: 20px; background: var(--paper); border-radius: 8px; } .analysis-search-snippet { color: var(--ink); white-space: pre-wrap; }
  @media (max-width: 600px) { .analysis-pair { grid-template-columns: 1fr; } .analysis-photos { grid-template-columns: repeat(auto-fill, minmax(95px, 1fr)); } form > button { justify-self: stretch; } }
</style>
