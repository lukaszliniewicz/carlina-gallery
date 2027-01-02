<!-- One photo, always on black, so that nothing tints its colours. It lies above the page from which it was opened. -->
<script lang="ts" module>
  // Whoever wants to see the details wants to see them for the next photo too.
  let withDetails = $state(false);
</script>

<script lang="ts">
  import { goto } from '$app/navigation';
  import { untrack } from 'svelte';
  import { innerWidth } from 'svelte/reactivity/window';
  import { keepTrying } from '../keep-trying';
  import { mark, type Area } from '../people/api';
  import CutOut from '../people/CutOut.svelte';
  import WhoIs from '../people/WhoIs.svelte';
  import { act, download, only, originalOf, type Target } from '../photos/actions';
  import { detailsOf, monthOf, type Photo } from '../photos/api';
  import Asking, { type Question } from '../photos/Asking.svelte';
  import type { Change } from '../photos/changes';
  import { clock, dayTitle, moment } from '../photos/dates';
  import type { PhotoList } from '../photos/list.svelte';
  import { isTrash } from '../photos/question';
  import { proportion } from '../photos/wall';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import Toast from '../ui/Toast.svelte';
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
  let failed = $state<'gone' | 'problem'>();
  const photo = $derived(around?.photo ?? (alone?.id === open ? alone : undefined));
  const previous = $derived(around?.before.at(-1));
  const next = $derived(around?.after[0]);
  const when = $derived(photo?.taken ? moment(photo.taken, photo.day_only) : t.photo.noDate);
  const short = $derived((innerWidth.current ?? 1000) <= 700);
  const role = $derived(session.current?.memberships.find(({ library_id }) => library_id === photo?.library)?.role);
  /** An address can also lead to a photo in the trash. */
  const trashed = $derived(isTrash(list.question) || Boolean(photo?.trashed));
  const altOf = ({ taken, day_only, place, name }: Photo) => (taken ? t.photos.alt(moment(taken, day_only), place) : name);

  $effect(() => {
    if ((!list.months && !list.problem) || photo) return;
    failed = undefined;
    return keepTrying((signal) => detailsOf(open, signal), ({ photo: found }) => (alone = found), (why) => (failed = why));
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

  let asking = $state<Question>();
  /** Counts what was changed here, so that the details are read again. */
  let changes = $state(0);

  /** The photo in which somebody marks a face, and what they have put into the frame */
  let marked = $state.raw<{ id: string; area?: Area }>();
  const marking = $derived(Boolean(photo) && marked?.id === photo?.id);

  function leave() {
    if (next) step(next);
    else if (previous) step(previous);
    else close();
  }

  /** Until the server has done it, somebody can have gone on to another photo. */
  const targetOf = (one: Photo): Target => ({
    ...only(one),
    leave: () => { if (open === one.id) leave(); },
    back: () => { if (!closed) step(one); }
  });
  const target = $derived(photo && targetOf(photo));

  async function changed() {
    changes += 1;
    // The list has a new version of its photos by itself.
    if (around) return;
    const id = open;
    const found = await detailsOf(id).then((details) => details.photo, () => undefined);
    // Without an answer, the photo is loaded as if somebody had just opened it, and that tries again.
    if (id === open) alone = found;
  }

  async function run(change: Change, said?: (photos: string) => string) {
    const done = Boolean(target) && (await act(list, target!, [change], said));
    if (done) await changed();
    return done;
  }

  function save(event: MouseEvent) {
    if (session.seesAllPlaces()) return; // The link itself is enough.
    event.preventDefault();
    if (target) void download(target);
  }

  const favourite = () => photo && run({ favourite: !photo.favourite });
  const trash = () => (trashed ? run({ restore: true }, t.done.restore) : role !== 'viewer' && run({ trash: true }, t.done.trash));

  let closed = false;
  function close() {
    clearTimeout(staying);
    if (closed) return;
    closed = true;
    onclose(photo);
  }

  /** Shows the photos from around the same day, whatever page this one was opened from. */
  function goToDay() {
    if (!photo) return;
    // All photos may lie below this one already. Closing it leads to its place among them.
    if (!list.question.selection && !list.question.sort) return close();
    clearTimeout(staying);
    void goto('/', { state: { at: { month: monthOf(photo, {}), share: 0, photo: photo.id, below: -window.innerHeight / 3 } } });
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
    // Above the photo there can be a question, or the list of all keys.
    if ([...document.querySelectorAll('dialog[open]')].some((other) => other !== dialog) || (event.target instanceof Element && event.target.closest('input, textarea, select'))) return;
    const way = marking ? 20 : 80;
    const moves = enlarged || marking;
    const inFrame: Record<string, (() => void) | undefined> = {
      ArrowLeft: moves ? () => stage?.move(way, 0) : previous && (() => step(previous)),
      ArrowRight: moves ? () => stage?.move(-way, 0) : next && (() => step(next)),
      ArrowUp: moves ? () => stage?.move(0, way) : undefined,
      ArrowDown: moves ? () => stage?.move(0, -way) : undefined,
      '+': () => stage?.enlarge(1.5),
      '=': () => stage?.enlarge(1.5),
      '-': () => stage?.enlarge(1 / 1.5)
    };
    const actions: typeof inFrame = marking ? inFrame : {
      ...inFrame,
      PageUp: previous && (() => step(previous)),
      PageDown: next && (() => step(next)),
      '0': () => enlarged && stage?.toggle(),
      i: () => (withDetails = !withDetails),
      f: event.repeat || trashed ? undefined : () => void favourite(),
      Delete: event.repeat || trashed ? undefined : () => void trash()
    };
    if (!(event.key in actions)) return;
    event.preventDefault();
    if (event.repeat && drawn !== open) return;
    actions[event.key]?.();
  }

  function escape(event: Event) {
    // Browsers let a page stop this only once, until somebody clicks again. Then the window closes in any case.
    if (!event.cancelable) return;
    event.preventDefault();
    if (marking) marked = undefined;
    else if (enlarged) stage?.toggle();
    else close();
  }
</script>

<svelte:window onkeydown={keys} />

<dialog bind:this={dialog} class={{ details: withDetails && photo && !marking }} aria-label={t.photo.title} oncancel={escape} onclose={close}>
  <header>
    <button type="button" aria-label={t.photo.close} title={t.photo.close} onclick={() => { if (marking) marked = undefined; else close(); }}><Icon name="back" /></button>
    <div class="about" aria-live="polite">
      {#if photo?.taken}
        <h2>{dayTitle(photo.taken, short)}</h2>
        <span>{[photo.day_only ? '' : clock(photo.taken), photo.place].filter(Boolean).join(', ')}</span>
      {:else if photo}<h2>{t.photo.noDate}</h2>{#if photo.place}<span>{photo.place}</span>{/if}{/if}
    </div>
    {#if photo && !marking}
      <button
        class="enlarge" type="button" aria-label={enlarged ? t.photo.fit : t.photo.enlarge} title={enlarged ? t.photo.fit : t.photo.enlarge}
        onclick={() => stage?.toggle()}
      ><Icon name={enlarged ? 'reduce' : 'enlarge'} /></button>
      {#if !trashed}
        <button
          class={{ loved: photo.favourite }} type="button" aria-label={t.actions.favourite} title={t.actions.favourite}
          aria-pressed={photo.favourite} onclick={favourite}
        ><Icon name="heart" /></button>
        <button type="button" aria-label={t.actions.albumLong} title={t.actions.albumLong} onclick={() => (asking = 'album')}><Icon name="album" /></button>
        <a href={originalOf(photo.id)} download onclick={save} aria-label={t.photo.download} title={t.photo.download}><Icon name="download" /></a>
      {/if}
      <button
        type="button" aria-label={t.photo.details} title={t.photo.details} aria-pressed={withDetails}
        onclick={() => (withDetails = !withDetails)}
      ><Icon name="info" /></button>
      {#if trashed}
        <button class="restore" type="button" onclick={trash}><Icon name="restore" />{t.actions.restore}</button>
      {:else if role !== 'viewer'}
        <button type="button" aria-label={t.actions.trashLong} title={t.actions.trashLong} onclick={trash}><Icon name="trash" /></button>
      {/if}
    {/if}
  </header>
  {#if photo}
    <Stage bind:this={stage} bind:enlarged {photo} {previous} {next} {altOf} {marking} onstep={step} onclose={close} />
    {#if marking}
      <div class="mark">
        <p>{t.people.markHelp}</p>
        <!-- svelte-ignore a11y_autofocus (so that the arrows and Enter do it all) -->
        <button class="primary-action" type="button" autofocus onclick={() => (marked = { id: photo.id, area: stage?.framed() })}>{t.people.who}</button>
        <button class="secondary-action" type="button" onclick={() => { marked = undefined; asking = 'person'; }}>{t.people.noFace}</button>
        <button class="quiet-action" type="button" onclick={() => (marked = undefined)}>{t.common.cancel}</button>
      </div>
    {:else}
      <!-- For the mouse and the finger. The arrows do the same for everybody else. -->
      <div class="strip" bind:this={strip} aria-hidden="true">
        {#each [...(around?.before ?? []), photo, ...(around?.after ?? [])] as other (other.id)}
          <button
            type="button" tabindex="-1" aria-current={other.id === open || undefined} style:width="{56 * proportion(other)}px"
            onclick={() => { if (other.id !== open) step(other); }}
          ><Picture photo={other} width={56 * proportion(other)} alt="" /></button>
        {/each}
      </div>
      {#if withDetails}
        <Facts {photo} {changes} readonly={trashed} onday={trashed ? undefined : goToDay} onask={(question) => (asking = question)} onmark={() => (marked = { id: photo.id })} onchange={run} />
      {/if}
    {/if}
  {:else if failed}
    <div class="gone">
      {#if failed === 'gone'}<h2>{t.photo.gone}</h2><p>{t.photo.goneHelp}</p>{:else}<p role="alert">{t.common.tryingAgain}</p>{/if}
      <button class="secondary-action" type="button" onclick={close}>{t.photo.close}</button>
    </div>
  {/if}
  {#if asking && photo && target}
    <Asking question={asking} {list} {target} count={1} photos={[photo]} onclose={() => (asking = undefined)} onchanged={() => void changed()} />
  {/if}
  {#if marking && marked?.area && photo}
    {@const { id } = photo}
    {@const { area } = marked}
    <WhoIs library={photo.library} save={(who) => mark(id, area, who)} said={t.people.marked} onclose={(done) => (marked = done ? undefined : { id })}>
      {#snippet picture()}<CutOut {photo} {area} />{/snippet}
    </WhoIs>
  {/if}
  <Toast />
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

  .loved :global(svg) {
    color: var(--thistle);
    fill: currentColor;
  }

  header .restore {
    display: flex;
    align-items: center;
    width: auto;
    padding: 0 14px;
    gap: 8px;
  }

  header [aria-pressed='true']:not(.loved) {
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

  .mark {
    display: flex;
    grid-row: 3;
    flex-wrap: wrap;
    align-items: center;
    justify-content: center;
    min-height: 76px;
    padding: 12px 16px;
    gap: 12px 16px;
  }

  .mark p {
    flex: 0 1 auto;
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

    header button,
    header a {
      width: 44px;
    }

    h2 {
      font-size: 16px;
    }

    .about {
      margin-left: 2px;
    }

    .about span {
      font-size: 14px;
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
