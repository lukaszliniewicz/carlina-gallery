<!-- A page with a timeline: all photos, or those that belong to a question. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { onMount, tick, untrack, type Snippet } from 'svelte';
  import AlbumForm from '../albums/AlbumForm.svelte';
  import { arrange, type Album } from '../albums/api';
  import Bar from '../frame/Bar.svelte';
  import type { Person } from '../people/api';
  import { conditionsIn } from '../search/labels';
  import Labels from '../search/Labels.svelte';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Viewer from '../viewer/Viewer.svelte';
  import Toast from '../ui/Toast.svelte';
  import { message } from '../ui/message.svelte';
  import type { Photo, Question } from './api';
  import { Chosen } from './chosen.svelte';
  import { monthName } from './dates';
  import { PhotoList } from './list.svelte';
  import Picked from './Picked.svelte';
  import Timeline from './Timeline.svelte';

  let { question = {}, within = '', search = false, title, none = t.photos.none, noneHelp = t.photos.noneHelp, help, above, album, person, collect, before, end, onperson }: {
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
    /** The album with these photos, which can be taken out and put in order. */
    album?: Album;
    /** These are the photos with somebody, who can be taken out of some of them. */
    person?: Person;
    /** Something about this person has changed. */
    onperson?: () => void;
    /** The album for which photos are being chosen here. Nothing else can be done with them then. */
    collect?: Album;
    /** In the bar, in front of the title and at its end. */
    before?: Snippet;
    end?: Snippet;
  } = $props();

  // Another question is another page, so the list is made once.
  const list = untrack(() => new PhotoList(question));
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

  const mostCommon = (names: string[]) => Object.values(Object.groupBy(names, (name) => name))
    .toSorted((a, b) => (b?.length ?? 0) - (a?.length ?? 0))[0]?.[0];

  const empty = $derived(list.months?.length === 0);
  const mayAdd = $derived(!question.selection && !collect && session.mayAddFolders());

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

  // New photos appear by themselves, sooner while there are none at all.
  $effect(() => {
    const again = setInterval(() => {
      // Asking again what fits best is work for a model, and the answer would be the same.
      if (document.visibilityState === 'visible' && (question.sort !== 'meaning' || list.problem)) void list.refresh();
    }, empty || list.problem ? 10_000 : 60_000);
    return () => clearInterval(again);
  });
</script>

<!-- On the page of a person, a search goes on with their photos. -->
<Bar title={heading} search={search || !!person} {before} children={end} />
<Picked {list} {chosen} title={heading} {album} {person} {onperson} {collect} bind:placing onend={() => place()} />
<main>
  {#if conditions.length}
    <Labels {conditions} onall={list.total ? () => chosen.all() : undefined} onkeep={list.total && !collect ? () => (keeping = true) : undefined} />
  {/if}
  {@render above?.()}
  {#if list.problem}<p class="form-message error problem" role="alert">{list.problem === 'meaning' ? t.photos.noMeaning : t.photos.problem}</p>{/if}
  {#if empty}
    <div class="none">
      <h2>{conditions.length ? t.search.none : none}</h2>
      <p>{conditions.length ? t.search.noneHelp : noneHelp}</p>
      {#if mayAdd}<a class="primary-action" href="/settings/folders">{t.photos.addFolder}</a>{/if}
    </div>
  {:else}
    {#if help}<p class="help">{help}</p>{/if}
    <Timeline bind:this={timeline} {list} {chosen} choosing={!!collect} {hrefOf} onopen={open} onpick={placing ? place : undefined} bind:month />
  {/if}
</main>
{#if keeping}
  <AlbumForm selection={question.selection} near={mostCommon(list.present.map(({ library }) => library))} onsaved={({ id }) => void goto(`/albums/${id}`)} onclose={() => (keeping = false)} />
{/if}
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
