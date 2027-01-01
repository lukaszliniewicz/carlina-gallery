<!-- A page with a timeline: all photos, or those that belong to a question. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { flushSync, onMount, tick, untrack, type Snippet } from 'svelte';
  import AlbumForm from '../albums/AlbumForm.svelte';
  import { arrange, type Album } from '../albums/api';
  import type { Arrivals } from '../arrivals/arrivals.svelte';
  import Arriving from '../arrivals/Arriving.svelte';
  import Bar from '../frame/Bar.svelte';
  import type { Person } from '../people/api';
  import { addressOf, conditionsIn, mannerIn, mayOrder } from '../search/labels';
  import Labels from '../search/Labels.svelte';
  import { session } from '../session.svelte';
  import Next from '../steps/Next.svelte';
  import { t } from '../text';
  import Viewer from '../viewer/Viewer.svelte';
  import Toast from '../ui/Toast.svelte';
  import { message } from '../ui/message.svelte';
  import { act, only } from './actions';
  import { fitting, type Photo, type Question } from './api';
  import { carried } from './carried.svelte';
  import { suggestions } from './changes';
  import { Chosen } from './chosen.svelte';
  import { monthName } from './dates';
  import { PhotoList } from './list.svelte';
  import Picked from './Picked.svelte';
  import SecondLook from './SecondLook.svelte';
  import Timeline from './Timeline.svelte';

  let { question = {}, within = '', search = false, title, none = t.photos.none, noneHelp = t.photos.noneHelp, help, above, arrivals, album, person, collect, movable = false, before, end, oncount }: {
    question?: Question;
    /** The same question in the address of an opened photo, so that its arrows lead through these photos. */
    within?: string;
    /** Whether the photos here can be searched. */
    search?: boolean;
    /** Without a title, the bar shows the month that is on the screen. */
    title?: string;
    none?: string;
    noneHelp?: string;
    /** Something to know about these photos, above them. */
    help?: string;
    /** What else is on the page, above them. */
    above?: Snippet;
    /** What is still on its way to this page. */
    arrivals?: Arrivals;
    /** The album with these photos, which can be taken out and put in order. */
    album?: Album;
    /** These are the photos with somebody, who can be taken out of some of them. */
    person?: Person;
    /** The album for which photos are being chosen here. Nothing else can be done with them then. */
    collect?: Album;
    /** Somebody can drag the photos to another folder. */
    movable?: boolean;
    /** How many photos there are now, when that has changed. */
    oncount?: (photos: number) => void;
    /** In the bar, in front of the title and at its end. */
    before?: Snippet;
    end?: Snippet;
  } = $props();

  // Another question is another page, so the list is made once. Only the order of a search can change on the same page.
  const list = untrack(() => new PhotoList(question));
  let asked = untrack(() => question);
  $effect(() => {
    if (JSON.stringify(question) === JSON.stringify(asked)) return;
    asked = question;
    void list.reorder(question).then(tick).then(() => window.scrollTo({ top: 0 }));
  });
  const chosen = new Chosen(list);
  let month = $state<string>();
  /** The chosen photos wait for the one that they should come before. */
  let placing = $state(false);
  /** An album is being made of the labels. */
  let keeping = $state(false);
  const conditions = $derived(search ? conditionsIn(within) : []);

  async function place(photo?: Photo) {
    const which = chosen.which();
    if (!album || !('photos' in which) || (photo && chosen.has(photo.id))) return;
    placing = false;
    try {
      // They keep the order that they have now.
      await arrange(album.id, list.present.filter(({ id }) => chosen.has(id)).map(({ id }) => id), photo?.id);
      chosen.clear();
    } catch {
      message.say(t.done.problem);
    }
    await list.refresh(list.months?.map(({ month }) => month));
  }

  let dragged = $state(0);
  let badge = $state<HTMLElement>();

  /** Drags the chosen photos, or only this one if it is not among them. */
  function carry(photo: Photo, event: DragEvent) {
    if (!badge) return;
    const all = chosen.count > 0 && chosen.has(photo.id);
    flushSync(() => (dragged = all ? chosen.count : 1));
    // The number beside the pointer says how many go. A stretch that is still loading comes too late for that.
    const which = chosen.which();
    const meant = chosen.meant();
    const release = chosen.release();
    carried.start(event, dragged, badge, async ({ id, name, above }) => {
      const target = all ? { which: () => which, meant: () => meant } : only(photo);
      const done = await act(list, { ...target, above }, [{ move: { to: id, number: true } }], (photos, along) => t.done.move(photos, name, along));
      if (done && all) release();
    });
  }

  const mostCommon = (names: string[]) => Object.values(Object.groupBy(names, (name) => name))
    .toSorted((a, b) => (b?.length ?? 0) - (a?.length ?? 0))[0]?.[0];

  const empty = $derived(list.months?.length === 0);
  /** The model that has found no photo fitting. */
  const unfitting = $derived(empty && list.question.byDate ? list.judge : undefined);
  /** The words that are in no photo, if the gallery can look for what the photos show instead. */
  let shown = $state<string>();
  $effect(() => {
    // With several, only a person can say which of them the photos should show.
    const [words, ...others] = empty ? conditions.filter(([kind]) => ['words', 'meaning', 'like'].includes(kind)) : [];
    shown = undefined;
    if (words?.[0] !== 'words' || others.length) return;
    const under = new AbortController();
    suggestions(words[1], { kind: 'meaning' }, under.signal).then(
      (found) => { if (!under.signal.aborted && found.length) shown = words[1]; },
      () => undefined // Then the page only says that there is nothing.
    );
    return () => under.abort();
  });
  const mayAdd = $derived(!question.selection && !collect && !arrivals?.some && session.mayAddFolders());

  let timeline = $state<ReturnType<typeof Timeline>>();
  const hrefOf = ({ id }: Photo) => `/photo/${id}${within}`;
  // An opened photo has an address of its own, but this page stays where it is underneath.
  const opened = $derived(page.shallow?.url.pathname.startsWith('/photo/') ? page.shallow.params?.id : undefined);

  function open(photo: Photo, replace = false) {
    void goto(hrefOf(photo), { shallow: true, replace });
  }

  // The viewer may have been closed with the browser's own way back, so this does not wait for its button.
  let seen = $state<string>();
  $effect(() => {
    if (opened || !seen) return;
    const last = seen;
    seen = undefined;
    void tick().then(() => timeline?.reveal(last));
  });

  const heading = $derived(title ?? (conditions.length && list.months ? t.photos.count(list.total) : month ? monthName(month) : t.pages.photos));

  onMount(() => {
    void list.refresh();
    return () => list.close();
  });

  $effect(() => {
    if (!list.months) return;
    const { total } = list;
    untrack(() => oncount?.(total));
  });

  // New photos appear by themselves, sooner while there are none at all or many are coming.
  $effect(() => {
    const again = setInterval(() => {
      // Asking again what fits best is work for a model, and the answer would be the same.
      if (document.visibilityState === 'visible' && (question.sort !== 'meaning' || list.problem)) void list.refresh();
    }, empty && arrivals?.some ? 5_000 : empty || list.problem || arrivals?.some ? 15_000 : 60_000);
    return () => clearInterval(again);
  });
</script>

<!-- On the page of a person, a search goes on with their photos. -->
<Bar title={heading} search={search || !!person} {before} children={end} />
<Picked {list} {chosen} title={heading} {album} {person} {collect} bind:placing onend={() => place()} />
<main>
  {#if conditions.length}
    <Labels {conditions} order={mayOrder(conditions) && (list.total > 1 || question.byDate) ? (mannerIn(within).order ?? 'best') : undefined} onall={list.total ? () => chosen.all() : undefined} onkeep={list.total && !collect ? () => (keeping = true) : undefined} />
  {/if}
  {@render above?.()}
  {#if list.problem}<p class="form-message error problem" role="alert">{list.problem === 'meaning' ? t.photos.noMeaning : t.photos.problem}</p>{/if}
  {#if list.question.byDate && list.total}<p class="help">{t.search.dated(list.judge)}</p>{/if}
  {#if question.sort === 'meaning' && (list.total > 1 || question.byDate) && conditions.some(([kind]) => kind === 'meaning')}
    <SecondLook {list} selection={question.selection} resting={question.byDate} wanted={mannerIn(within)} engaged={() => !!opened || chosen.count > 0 || window.scrollY > 100 || !!document.activeElement?.closest('.timeline')} />
  {/if}
  {#if list.unprepared}<p class="help">{t.photos.unprepared(list.unprepared)}</p>{/if}
  {#if empty}
    <div class="none">
      <h2>{unfitting ? t.search.noneFits : conditions.length ? t.search.none : arrivals?.some ? t.arrivals.first : none}</h2>
      <p>{unfitting ? t.search.noneFitsHelp(unfitting) : shown ? t.search.noneNamed(shown) : conditions.length ? t.search.noneHelp : arrivals?.some ? t.arrivals.firstHelp : arrivals?.outOfReach ? t.arrivals.outOfReach : mayAdd ? t.arrivals.choose : noneHelp}</p>
      {#if shown}<a class="primary-action" href={addressOf(page.url.pathname, conditions.map((label) => (label[0] === 'words' ? ['meaning', label[1]] : label)), page.url.searchParams.get('for'))}>{t.search.showing(shown)}</a>
      {:else if mayAdd && arrivals?.outOfReach}<a class="primary-action" href="/settings/folders">{t.arrivals.folders}</a>
      {:else if mayAdd}<a class="primary-action" href="/setup">{t.photos.addFolder}</a>{/if}
    </div>
  {:else}
    {#if help}<p class="help">{help}</p>{/if}
    {#if arrivals?.many}<Arriving {arrivals} />{/if}
    {#if arrivals && !arrivals.looking && list.total}<Next />{/if}
    <Timeline bind:this={timeline} {list} {chosen} choosing={!!collect} {hrefOf} onopen={open} onpick={placing ? place : undefined} oncarry={movable ? carry : undefined} bind:month />
  {/if}
</main>
{#if keeping}
  <AlbumForm selection={question.byDate ? fitting(question.selection) : question.selection} near={mostCommon(list.present.map(({ library }) => library))} onsaved={({ id }) => void goto(`/albums/${id}`)} onclose={() => (keeping = false)} />
{/if}
{#if movable}<div class="badge" bind:this={badge} aria-hidden="true">{t.photos.count(dragged)}</div>{/if}
{#if !opened}<Toast />{/if}
{#if opened}<Viewer {list} id={opened} bind:shown={seen} onstay={(photo) => open(photo, true)} onclose={() => history.back()} />{/if}

<style>
  .problem {
    margin: 8px 72px 8px 8px;
  }

  .help {
    max-width: 70ch;
    padding: 4px 8px 14px;
    color: var(--quiet);
  }

  /* The browser takes a picture of it, which follows the pointer. */
  .badge {
    position: fixed;
    top: -100px;
    padding: 8px 14px;
    border-radius: 8px;
    color: var(--on-thistle);
    background: var(--thistle);
    font-weight: 600;
  }

  .none {
    display: grid;
    max-width: 46ch;
    padding: 14vh 8px 0;
    gap: 12px;
    justify-items: start;
  }

  .none p {
    margin-bottom: 8px;
    color: var(--quiet);
  }

  @media (max-width: 700px) {
    .problem {
      margin: 8px 12px;
    }

    .none,
    .help {
      padding-inline: 12px;
    }
  }
</style>
