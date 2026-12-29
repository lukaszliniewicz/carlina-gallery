<!-- One photo in every quality, one after the other in the same place: a change shows what two pictures side by side hide. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { APIError, type AuthenticatedSession } from '../auth';
  import { fileSize } from '../photos/facts';
  import { t } from '../text';
  import { makeSamples, type Format, type Quality, type Samples } from './api';

  let { auth, format }: { auth: AuthenticatedSession; format: Format } = $props();

  const words = $derived(t.previewSettings.compare);
  const name = $props.id();

  let samples = $state.raw<Samples>();
  let shown = $state<Quality | 'original'>('original');
  let busy = $state(false);
  let problem = $state('');
  let frame = $state<HTMLElement>();
  /** Photos that were here already, as many as the server takes. */
  let seen: string[] = [];
  let request = 0;
  /** The gallery makes the pictures of one photo at a time. */
  let last: Promise<unknown> = Promise.resolve();

  // One pixel of the preview is one pixel of the screen.
  const scale = window.devicePixelRatio || 1;
  const pictures = $derived(
    samples
      ? [{ quality: 'original' as const, ...samples.original }, ...samples.samples].map((picture) => ({ ...picture, label: words.names[picture.quality] }))
      : []
  );

  async function load(photo: { asset_id?: string; not?: string[] }) {
    const mine = ++request;
    busy = true;
    problem = '';
    try {
      await last;
      if (mine !== request) return;
      const making = makeSamples(auth.csrf_token, format, photo);
      last = making.catch(() => undefined);
      const made = await making;
      if (mine !== request) return;
      const another = made.asset_id !== samples?.asset_id;
      samples = made;
      seen = [...new Set([...seen, made.asset_id])].slice(-1000);
      if (another) requestAnimationFrame(() => frame?.scrollTo((made.width / scale - frame.clientWidth) / 2, (made.height / scale - frame.clientHeight) / 2));
    } catch (error) {
      if (mine !== request) return;
      const code = error instanceof APIError ? error.code : '';
      // After the last photo it starts again with the first one.
      if (code === 'no_photos' && photo.not?.length) {
        seen = [];
        return void load({});
      }
      problem = code === 'no_photos' ? words.noPhotos : code === 'busy' ? words.busy : words.problem;
    } finally {
      if (mine === request) busy = false;
    }
  }

  // Another format shows the same photo.
  $effect(() => {
    void format;
    untrack(() => void load(samples ? { asset_id: samples.asset_id } : {}));
    return () => void (request += 1);
  });

  /** A mouse moves the picture as a finger does. */
  function drag(event: PointerEvent) {
    if (event.pointerType !== 'mouse' || event.button !== 0 || !frame) return;
    event.preventDefault();
    frame.focus();
    frame.setPointerCapture(event.pointerId);
  }
  function move(event: PointerEvent) {
    if (frame?.hasPointerCapture(event.pointerId)) frame.scrollBy(-event.movementX, -event.movementY);
  }
</script>

<section aria-labelledby="{name}-title" aria-busy={busy}>
  <h3 id="{name}-title">{words.title}</h3>
  <p>{words.help}</p>
  {#if samples}
    <!-- A picture that is larger than its frame has to be reachable with the keyboard. -->
    <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
    <div class="frame" class:busy bind:this={frame} role="group" aria-label={words.part} tabindex="0" onpointerdown={drag} onpointermove={move}>
      <div style:width="{samples.width / scale}px" style:height="{samples.height / scale}px">
        {#each pictures as picture (picture.address)}
          <img src={picture.address} alt={picture.label} class:shown={picture.quality === shown} aria-hidden={picture.quality !== shown} draggable="false" />
        {/each}
      </div>
    </div>
    <fieldset>
      <legend>{words.show}</legend>
      {#each pictures as picture (picture.quality)}
        <label>
          <input type="radio" {name} value={picture.quality} bind:group={shown} />
          <span><strong>{picture.label}</strong> {picture.quality === 'original' ? '' : fileSize(picture.bytes)}</span>
        </label>
      {/each}
    </fieldset>
  {:else if busy}
    <p role="status">{words.making}</p>
  {/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  {#if samples || problem}
    <div class="actions">
      <button class="secondary-action" type="button" disabled={busy} onclick={() => load({ not: seen })}>{busy ? words.making : samples ? words.another : t.common.tryAgain}</button>
    </div>
  {/if}
</section>

<style>
  section {
    display: grid;
    gap: 14px;
  }

  h3 {
    font-size: 16px;
  }

  p {
    max-width: 62ch;
    color: var(--quiet);
  }

  .form-message {
    color: var(--bad);
  }

  .frame {
    max-width: 100%;
    height: min(58dvh, 460px);
    overflow: auto;
    border-radius: 8px;
    background: var(--panel);
    cursor: grab;
    overscroll-behavior: contain;
    scrollbar-width: none;
  }

  .frame:active {
    cursor: grabbing;
  }

  .frame.busy {
    opacity: 0.5;
  }

  .frame div {
    position: relative;
  }

  img {
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    visibility: hidden;
    user-select: none;
  }

  img.shown {
    visibility: visible;
  }

  fieldset {
    display: flex;
    flex-wrap: wrap;
    margin: 0;
    padding: 0;
    gap: 8px;
    border: 0;
  }

  legend {
    margin-bottom: 8px;
    padding: 0;
    color: var(--quiet);
    font-size: 15px;
  }

  label {
    position: relative;
    display: grid;
    min-height: 44px;
    padding: 6px 14px;
    align-items: center;
    border-radius: 8px;
    box-shadow: inset 0 0 0 1px var(--edge);
    cursor: pointer;
  }

  label:has(:checked) {
    box-shadow: inset 0 0 0 2px var(--thistle);
  }

  label:has(:focus-visible) {
    outline: 2px solid var(--thistle);
    outline-offset: 2px;
  }

  input {
    position: absolute;
    opacity: 0;
  }
</style>
