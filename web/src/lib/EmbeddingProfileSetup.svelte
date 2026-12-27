<script lang="ts">
  import { onDestroy } from 'svelte';
  import { embeddingProfilePreview } from './runtime-settings';

  let { disabled, onstage }: { disabled: boolean; onstage: (definition: string, credential: string) => Promise<boolean> } = $props();
  let definition = $state('');
  let credential = $state('');
  let fileMessage = $state('');
  let reading = $state(false);
  let fileGeneration = 0;
  let disposed = false;
  const preview = $derived.by(() => { try { return embeddingProfilePreview(definition); } catch { return null; } });
  const issue = $derived.by(() => { if (!definition) return ''; try { embeddingProfilePreview(definition); return ''; } catch (error) { return error instanceof Error ? error.message : 'The model profile is invalid.'; } });
  onDestroy(() => { disposed = true; fileGeneration++; credential = ''; });

  async function readProfile(event: Event) {
    const input = event.currentTarget as HTMLInputElement;
    const file = input.files?.[0];
    const generation = ++fileGeneration;
    if (!file || disabled) { input.value = ''; return; }
    reading = true; fileMessage = '';
    try {
      if (file.size > 64 * 1024) throw new Error();
      const value = await file.text();
      if (disposed || generation !== fileGeneration) return;
      embeddingProfilePreview(value);
      definition = value;
      fileMessage = 'Model profile loaded. Check the summary before staging it.';
    } catch {
      if (!disposed && generation === fileGeneration) { definition = ''; fileMessage = 'Choose a path-free model profile JSON file smaller than 64 KB.'; }
    } finally { input.value = ''; if (!disposed && generation === fileGeneration) reading = false; }
  }

  async function stage(event: SubmitEvent) {
    event.preventDefault();
    if (disabled || reading || !preview || issue) return;
    const supplied = credential;
    credential = '';
    const staged = await onstage(definition, supplied);
    if (!disposed && staged) definition = '';
  }
</script>

<details class="model-setup">
  <summary>Add Qwen, EmbeddingGemma 2 or another image-embedding model</summary>
  <form onsubmit={stage}>
    <p>Keep local CPU search as your default and add an optional service. Start the model separately on a literal loopback address, or connect it through a private tunnel, then import its prepared profile. The profile pins the model, dimensions, image input and public validation canaries.</p>
    <p>For Qwen and EmbeddingGemma 2, use the documented templates and <code>galleryd settings prepare-embedding-profile</code>. An MCP assistant can help prepare and check the JSON. A text-only OpenAI-compatible endpoint cannot index photos.</p>
    <a href="https://github.com/lukaszliniewicz/carlina-gallery/blob/main/docs/embedding-model-profiles.md" target="_blank" rel="noreferrer">Model setup and profile templates</a>
    <label>Prepared model profile file<input type="file" accept=".json,application/json" onchange={(event) => void readProfile(event)} disabled={disabled || reading} /></label>
    <label>Model profile JSON<textarea bind:value={definition} rows="8" spellcheck="false" disabled={disabled || reading} placeholder="Paste a prepared, path-free profile here"></textarea></label>
    {#if preview}<div class="profile-summary"><strong>{preview.name}</strong><span>{preview.model} · {preview.dimensions.toLocaleString()} dimensions</span><span>{preview.kind === 'llama_cpp' ? 'llama.cpp native image transport' : 'Typed multimodal embedding transport'}</span></div>{/if}
    <label>Service key <span class="optional">optional</span><input type="password" autocomplete="new-password" spellcheck="false" bind:value={credential} maxlength="4096" disabled={disabled || reading} /></label>
    <p>Staging does not activate the service or process photos. Validate and activate the draft in provider details, then build an index for a library. Changing the model requires new embeddings; the current index and photo previews are kept.</p>
    {#if issue}<p role="alert">{issue}</p>{/if}
    {#if fileMessage}<p role="status">{fileMessage}</p>{/if}
    <button class="secondary-action" type="submit" disabled={disabled || reading || !preview || Boolean(issue)}>{disabled ? 'Provider settings are busy' : 'Stage model profile'}</button>
  </form>
</details>

<style>
  .model-setup { border-top: 1px solid var(--line); padding: 20px 0; }
  summary { min-height: 44px; color: var(--ink); font-size: 15px; line-height: 1.7; cursor: pointer; padding: 8px 0; }
  form { display: grid; gap: 24px; max-width: 78ch; padding: 24px 0 8px; }
  p, a { margin: 0; color: var(--ink-soft); font-size: 14px; line-height: 1.8; }
  a { color: var(--purple); text-underline-offset: 3px; }
  label { display: grid; gap: 10px; color: var(--ink); font-size: 14px; line-height: 1.8; }
  input, textarea { box-sizing: border-box; max-width: 100%; min-width: 0; min-height: 44px; padding: 12px; border: 1px solid var(--line); border-radius: 6px; background: var(--paper); color: var(--ink); font: inherit; }
  textarea { width: 100%; resize: vertical; font-family: monospace; font-size: 13px; }
  .optional { color: var(--ink-soft); font-size: 12px; }
  .profile-summary { display: grid; gap: 8px; padding: 20px 0; border-block: 1px solid var(--line); overflow-wrap: anywhere; font-size: 14px; }
  .profile-summary span { color: var(--ink-soft); line-height: 1.7; }
  button { justify-self: start; min-height: 44px; }
  summary:focus-visible, a:focus-visible, input:focus-visible, textarea:focus-visible { outline: 2px solid var(--purple); outline-offset: 3px; }
  @media (max-width: 600px) { button { justify-self: stretch; } }
</style>
