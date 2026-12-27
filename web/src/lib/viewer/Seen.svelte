<!-- What a model has seen in a photo. Its tags are among the others, and a caption takes the place of its description. -->
<script lang="ts">
  import { getAssetAnalysis, putAssetAnalysisReview, type AssetAnalysis, type AssetAnalysisReviewInput } from '../asset-analysis';
  import type { Photo } from '../photos/api';
  import { session } from '../session.svelte';
  import { locale, t } from '../text';

  let { photo, description, readonly }: { photo: Photo; description: string; readonly: boolean } = $props();

  let open = $state(false);
  let known = $state.raw<AssetAnalysis>();
  let draft = $state<string>();
  let busy = $state(false);
  let problem = $state('');

  const seen = $derived(known?.asset_id === photo.id ? known : undefined);
  const may = $derived(!readonly && seen?.can_review === true);
  const text = $derived(String((seen?.components.ocr?.status === 'ok' && seen.components.ocr.data?.text) || ''));
  const landmarks = $derived([...new Set(
    seen?.components.landmarks?.status === 'ok' ? (seen.components.landmarks.data?.candidates as { name: string }[]).map(({ name }) => name) : []
  )]);
  const by = $derived(seen?.provenance.caption);
  const day = new Intl.DateTimeFormat(locale, { dateStyle: 'long' });

  $effect(() => {
    if (!open || seen) return;
    const under = new AbortController();
    draft = undefined;
    problem = '';
    void load(under.signal);
    return () => under.abort();
  });

  async function load(signal?: AbortSignal) {
    try {
      known = await getAssetAnalysis(photo.id, photo.version, fetch, signal);
    } catch {
      if (!signal?.aborted) problem = t.common.loadProblem;
    }
  }

  async function correct(what: Partial<AssetAnalysisReviewInput>) {
    if (!seen || busy) return;
    busy = true;
    problem = '';
    const { generation, input } = seen.review;
    try {
      await putAssetAnalysisReview(
        { ...input, ...what, asset_id: photo.id, revision_id: seen.revision_id, expected_generation: generation, request_key: crypto.randomUUID() },
        session.current?.csrf_token ?? ''
      );
      draft = undefined;
      await load();
    } catch {
      problem = t.common.saveProblem;
    }
    busy = false;
  }

  function save(event: SubmitEvent) {
    event.preventDefault();
    void correct({ text_override: draft?.trim() ?? '' });
  }
</script>

<details bind:open>
  <summary>{t.photo.description}</summary>
  <p>{description}</p>
  {#if landmarks.length}
    <h3>{t.seen.landmarks}</h3>
    <ul>
      {#each landmarks as name (name)}
        <li>
          {name}
          {#if may}
            <button type="button" disabled={busy} aria-label={t.seen.removeName(name)} onclick={() => correct({ blocked_landmark_names: [...(seen?.review.input.blocked_landmark_names ?? []), name] })}>{t.seen.remove}</button>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
  {#if draft !== undefined}
    <form class="field" onsubmit={save}>
      <label for="seen-text">{t.seen.text}</label>
      <!-- svelte-ignore a11y_autofocus (somebody has just asked for this field) -->
      <textarea id="seen-text" rows="5" maxlength="8192" autofocus bind:value={draft}></textarea>
      <div class="actions">
        <button class="primary-action" disabled={busy}>{t.common.save}</button>
        <button class="quiet-action" type="button" onclick={() => (draft = undefined)}>{t.common.cancel}</button>
      </div>
    </form>
  {:else if text}
    <h3>{t.seen.text} {#if may}<button type="button" aria-label={t.seen.changeText} onclick={() => (draft = text)}>{t.photo.change}</button>{/if}</h3>
    <p class="text">{text}</p>
  {/if}
  {#if by}<p class="by">{t.seen.by(by.model, day.format(new Date(by.published_at)))}</p>{/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
</details>

<style>
  details {
    margin-top: 26px;
    padding-top: 18px;
    border-top: 1px solid var(--line);
  }

  summary {
    cursor: pointer;
  }

  p,
  ul,
  form {
    margin-top: 10px;
  }

  h3 {
    display: flex;
    margin-top: 18px;
    align-items: center;
    justify-content: space-between;
    font-size: 16px;
  }

  ul {
    padding: 0;
    list-style: none;
  }

  li {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
  }

  h3 button,
  li button {
    min-height: 44px;
    margin: -8px;
    padding: 0 8px;
    color: var(--thistle);
    font: 400 15px var(--text);
  }

  .text {
    overflow-wrap: anywhere;
    white-space: pre-line;
  }

  .by {
    color: var(--quiet);
    font-size: 15px;
  }

  textarea {
    resize: vertical;
  }
</style>
