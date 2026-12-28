<!-- One photo, always on black, so that nothing tints its colours. It lies above the page from which it was opened. -->
<script lang="ts" module>
  // Whoever wants to see the details wants to see them for the next photo too.
  let withDetails = $state(false);
</script>

<script lang="ts">
  import { untrack } from 'svelte';
  import { detailsOf, monthOf, type Photo } from '../photos/api';
  import { moment } from '../photos/dates';
  import type { PhotoList } from '../photos/list.svelte';
  import { proportion } from '../photos/wall';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import Picture from '../ui/Picture.svelte';
  import Facts from './Facts.svelte';
  import Stage from './Stage.svelte';

  let { list, id, shown = $bindable(), onstay, onclose }: {
    list: PhotoList;
    /** The photo in the address. */
    id: string;
    /** The photo on the stage. */
    shown?: string;
    /** Somebody has gone on to another photo and stays there, so the address should follow. */
    onstay: (photo: Photo) => void;
    /** With the photo that was shown last, if there was one. */
    onclose: (photo?: Photo) => void;
  } = $props();

  const beside = 14;
  let dialog = $state<HTMLDialogElement>();
  let stage = $state<ReturnType<typeof Stage>>();
  let strip = $state<HTMLElement>();
  let enlarged = $state(false);

  // Browsers refuse more than a few address changes a second, so the address does not follow every step of a held key.
  let asked = '';
  let staying: ReturnType<typeof setTimeout> | undefined;
  $effect.pre(() => {
    if (id !== asked) shown = id;
  });
  $effect(() => () => clearTimeout(staying));

  function step(photo: Photo) {
    shown = photo.id;
    clearTimeout(staying);
    staying = setTimeout(() => {
      asked = photo.id;
      onstay(photo);
    }, 200);
  }

  const open = $derived(shown ?? id);
  const around = $derived(list.around(open, beside));
  /** A photo whose month is not loaded yet, or that is not in this list. */
  let alone = $state.raw<Photo>();
  let gone = $state(false);
  const photo = $derived(around?.photo ?? (alone?.id === open ? alone : undefined));
  const previous = $derived(around?.before.at(-1));
  const next = $derived(around?.after[0]);
  const when = $derived(photo?.taken ? moment(photo.taken, photo.day_only) : t.photo.noDate);
  const altOf = ({ taken, day_only, place, name }: Photo) => (taken ? t.photos.alt(moment(taken, day_only), place) : name);

  $effect(() => {
    if ((!list.months && !list.problem) || photo) return;
    const under = new AbortController();
    gone = false;
    detailsOf(open, under.signal).then(
      ({ photo: found }) => (alone = found),
      () => (gone = !under.signal.aborted)
    );
    return () => under.abort();
  });

  $effect(() => {
    if (!photo) return;
    const month = monthOf(photo, list.question);
    const needs = around?.needs ?? [];
    // The list only takes months that it knows, and perhaps it does not know them yet.
    void list.months;
    untrack(() => list.wantMonths([month, ...needs]));
  });
  $effect(() => () => list.wantMonths([]));

  $effect(() => {
    dialog?.showModal();
    const { title } = document;
    return () => (document.title = title);
  });
  $effect(() => {
    document.title = `${photo ? when : t.photo.title}, ${t.gallery}`;
  });

  // The photo on the stage stays in the middle of the strip.
  $effect(() => {
    const present = around && strip?.querySelector<HTMLElement>('[aria-current]');
    if (strip && present) strip.scrollLeft = present.offsetLeft - (strip.clientWidth - present.offsetWidth) / 2;
  });

  function close() {
    clearTimeout(staying);
    onclose(photo);
  }

  // A held key goes on only when the last photo is on the screen, so that it does not run on after it is let go.
  let drawn = '';
  $effect(() => {
    const present = open;
    const frame = requestAnimationFrame(() => (drawn = present));
    return () => cancelAnimationFrame(frame);
  });

  function keys(event: KeyboardEvent) {
    if (event.altKey || event.ctrlKey || event.metaKey) return;
    if (event.target instanceof Element && event.target.closest('input, textarea, select')) return;
    const way = 80;
    const actions: Record<string, (() => void) | undefined> = {
      ArrowLeft: enlarged ? () => stage?.move(way, 0) : previous && (() => step(previous)),
      ArrowRight: enlarged ? () => stage?.move(-way, 0) : next && (() => step(next)),
      ArrowUp: enlarged ? () => stage?.move(0, way) : undefined,
      ArrowDown: enlarged ? () => stage?.move(0, -way) : undefined,
      PageUp: previous && (() => step(previous)),
      PageDown: next && (() => step(next)),
      '+': () => stage?.enlarge(1.5),
      '=': () => stage?.enlarge(1.5),
      '-': () => stage?.enlarge(1 / 1.5),
      '0': () => enlarged && stage?.toggle(),
      i: () => (withDetails = !withDetails)
    };
    if (!(event.key in actions)) return;
    event.preventDefault();
    if (event.repeat && drawn !== open) return;
    actions[event.key]?.();
  }

  function escape(event: Event) {
    event.preventDefault();
    if (enlarged) stage?.toggle();
    else close();
  }
</script>

<svelte:window onkeydown={keys} />

<dialog bind:this={dialog} class={{ details: withDetails && photo }} aria-label={t.photo.title} oncancel={escape} onclose={close}>
  <header>
    <button type="button" aria-label={t.photo.close} title={t.photo.close} onclick={close}><Icon name="back" /></button>
    <div class="about" aria-live="polite">
      {#if photo}<h2>{when}</h2>{#if photo.place}<span>{photo.place}</span>{/if}{/if}
    </div>
    {#if photo}
      <button
        class="enlarge" type="button" aria-label={enlarged ? t.photo.fit : t.photo.enlarge} title={enlarged ? t.photo.fit : t.photo.enlarge}
        onclick={() => stage?.toggle()}
      ><Icon name={enlarged ? 'reduce' : 'enlarge'} /></button>
      <a href="/api/v1/gallery/assets/{photo.id}/original" download aria-label={t.photo.download} title={t.photo.download}><Icon name="download" /></a>
      <button
        type="button" aria-label={t.photo.details} title={t.photo.details} aria-pressed={withDetails}
        onclick={() => (withDetails = !withDetails)}
      ><Icon name="info" /></button>
    {/if}
  </header>
  {#if photo}
    <Stage bind:this={stage} bind:enlarged {photo} {previous} {next} {altOf} onstep={step} onclose={close} />
    <!-- For the mouse and the finger. The arrows do the same for everybody else. -->
    <div class="strip" bind:this={strip} aria-hidden="true">
      {#each [...(around?.before ?? []), photo, ...(around?.after ?? [])] as other (other.id)}
        <button
          type="button" tabindex="-1" aria-current={other.id === open || undefined} style:width="{56 * proportion(other)}px"
          onclick={() => { if (other.id !== open) step(other); }}
        ><Picture photo={other} width={56 * proportion(other)} alt="" /></button>
      {/each}
    </div>
    {#if withDetails}<Facts {photo} />{/if}
  {:else if gone}
    <div class="gone"><h2>{t.photo.gone}</h2><p>{t.photo.goneHelp}</p><button class="secondary-action" type="button" onclick={close}>{t.photo.close}</button></div>
  {/if}
</dialog>

<style>
  dialog {
    --thistle: #eaa3d1;
    --on-thistle: #33102a;
    --thistle-soft: #4a2140;
    --panel: #1d1d1f;
    --press: #313134;
    --quiet: #b0b0b6;
    --line: #38383c;
    --ink: #f2f2f3;
    --ground: #0d0d0e;
    --bad: #ffb1a6;
    --bad-soft: #4b1f1a;

    width: 100vw;
    max-width: none;
    height: 100dvh;
    max-height: none;
    padding: 0;
    border: 0;
    color: var(--ink);
    background: var(--ground);
    color-scheme: dark;
    overscroll-behavior: contain;
  }

  dialog[open] {
    display: grid;
    grid-template: auto minmax(0, 1fr) auto / minmax(0, 1fr) auto;
  }

  header {
    display: flex;
    grid-column: 1 / -1;
    align-items: center;
    height: 64px;
    padding: 0 10px;
    gap: 4px;
  }

  header button,
  header a {
    display: grid;
    flex: none;
    width: 48px;
    height: 48px;
    border-radius: 8px;
    place-items: center;
  }

  header button:hover,
  header a:hover {
    background: var(--press);
  }

  header [aria-pressed='true'] {
    color: var(--thistle);
    background: var(--thistle-soft);
  }

  .about {
    margin: 0 auto 0 8px;
    overflow: hidden;
    line-height: 1.25;
    white-space: nowrap;
  }

  h2 {
    overflow: hidden;
    font-size: 19px;
    text-overflow: ellipsis;
  }

  .about span {
    color: var(--quiet);
    font-size: 15px;
  }

  .strip {
    display: flex;
    grid-row: 3;
    padding: 10px;
    overflow-x: auto;
    gap: 3px;
    overscroll-behavior: contain;
    scrollbar-width: none;
  }

  .strip button {
    flex: none;
    height: 56px;
    opacity: 0.55;
  }

  .strip button:hover {
    opacity: 0.85;
  }

  .strip [aria-current] {
    margin: 0 6px;
    outline: 3px solid var(--thistle);
    opacity: 1;
  }

  dialog > :global(aside) {
    grid-row: 2 / 4;
    grid-column: 2;
  }

  .gone {
    display: grid;
    max-width: 44ch;
    padding: 20px;
    gap: 14px;
    justify-items: start;
    place-self: center;
  }

  .gone h2 {
    font-size: 24px;
  }

  @media (max-width: 700px) {
    dialog[open] {
      grid-template-columns: minmax(0, 1fr);
    }

    header {
      padding: 0 2px;
      gap: 0;
    }

    h2 {
      font-size: 17px;
    }

    .enlarge {
      display: none;
    }

    dialog.details {
      grid-template-rows: auto 42dvh minmax(0, 1fr);
    }

    .details .strip {
      display: none;
    }

    dialog > :global(aside) {
      grid-row: 3;
      grid-column: 1;
    }
  }
</style>
