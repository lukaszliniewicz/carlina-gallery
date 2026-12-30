<!-- Everybody who has a name, and the groups of faces that still need one. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import Bar from '../frame/Bar.svelte';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Toast from '../ui/Toast.svelte';
  import { message } from '../ui/message.svelte';
  import { decide, everybody, others, type Group, type People, type Person } from './api';
  import { keepUp, make } from './doing';
  import Doubt from './Doubt.svelte';
  import FacePicture from './FacePicture.svelte';
  import Naming from './Naming.svelte';

  type More = 'small' | 'hidden';
  type Opened = Partial<Record<More, { groups: Group[]; next?: string }>>;

  let known = $state.raw<People>();
  let problem = $state(false);
  /** The groups that are getting names, from the chosen one on */
  let naming = $state.raw<Group[]>();
  /** What is not on the page at first, as far as somebody has asked for it */
  let more = $state.raw<Opened>({});
  let later = $state.raw<string[]>([]);
  let busy = $state(false);
  let loading = $state(false);

  const doubt = $derived(known?.doubts.find(({ id }) => !later.includes(id)));
  /** With several libraries, it matters in which one somebody is. */
  const several = $derived(new Set(known?.people.map(({ library }) => library)).size > 1);
  const libraryOf = ({ library }: Person) => session.current?.memberships.find(({ library_id }) => library_id === library)?.library_name;

  /** As many as somebody has already asked for, which can be several pages. */
  async function asBefore(which: More, count: number, signal: AbortSignal) {
    let { groups, next } = await others(which, undefined, signal);
    while (next && groups.length < count) {
      const page = await others(which, next, signal);
      groups = [...groups, ...page.groups];
      next = page.next;
    }
    return { groups, next };
  }

  async function load(signal: AbortSignal) {
    loading = true;
    const open = untrack(() => Object.entries(more)) as [More, { groups: Group[] }][];
    const lists = open.map(async ([which, { groups }]) => [which, await asBefore(which, groups.length, signal)] as const);
    const [found, opened] = await Promise.all([everybody(signal), Promise.all(lists)]);
    return { found, opened: Object.fromEntries(opened) as Opened };
  }

  $effect(() => keepUp(load, ({ found, opened }) => {
    known = found;
    more = opened;
    problem = loading = false;
  }, () => (problem = true)));

  async function show(which: More) {
    const present = more[which];
    busy = true;
    try {
      const { groups, next } = await others(which, present?.next);
      // Everything can have been loaded again in the meantime.
      if (more[which] === present) more = { ...more, [which]: { groups: [...(present?.groups ?? []), ...groups], next } };
    } catch {
      message.say(t.common.loadProblem);
    }
    busy = false;
  }

  async function answer(same: boolean) {
    if (!doubt) return;
    const { id, one, other } = doubt;
    busy = true;
    if (await make(() => decide(id, same), !same ? t.people.apart : t.people.joined(one.name || other.name || t.people.unnamed))) later = [...later, id];
    busy = false;
  }
</script>

{#snippet who(person: Person)}
  <span class="face"><FacePicture face={person.cover} /></span>
  {#if person.name}<b>{person.name}</b>{/if}
  <span class="count">{t.photos.count(person.photos)}</span>
  {#if several && person.name}<span class="count">{libraryOf(person)}</span>{/if}
{/snippet}

{#snippet unnamed(groups: Group[])}
  <ul>
    {#each groups as group, index (group.id)}
      <li><button type="button" aria-label={t.people.nameThis(t.photos.count(group.photos))} onclick={() => (naming = groups.slice(index))}>{@render who(group)}</button></li>
    {/each}
  </ul>
{/snippet}

<Bar title={t.pages.people} search />
<main>
  {#if problem}<p class="form-message error" role="alert">{t.common.tryingAgain}</p>{/if}
  {#if known}
    {#if known.unsearched}<p class="help">{t.people.unsearched(known.unsearched)}</p>{/if}
    {#if doubt}<Doubt {doubt} {busy} onanswer={answer} onlater={() => (later = [...later, doubt.id])} />{/if}
    {#if !known.people.length && !known.groups.length && !known.small}
      <div class="none"><h2>{t.people.none}</h2><p>{t.people.noneHelp}</p></div>
    {/if}
    <ul>{#each known.people as person (person.id)}<li><a href="/people/{person.id}">{@render who(person)}</a></li>{/each}</ul>
    {#if known.groups.length}
      {@const groups = known.groups}
      <header><h2>{t.people.unnamed}</h2><button class="secondary-action" type="button" onclick={() => (naming = groups)}>{t.people.nameThem}</button></header>
      {@render unnamed(groups)}
    {/if}
    {#if more.small}{@render unnamed(more.small.groups)}{/if}
    {#if known.small && (!more.small || more.small.next)}
      <button class="quiet-action more" type="button" disabled={busy || loading} onclick={() => show('small')}>{more.small ? t.people.more : t.people.small(known.small)}</button>
    {/if}
    {#if more.hidden}
      <header><h2>{t.people.hiddenOnes}</h2></header>
      <ul>{#each more.hidden.groups as person (person.id)}<li><a href="/people/{person.id}" aria-label={person.name ? undefined : t.people.unnamed}>{@render who(person)}</a></li>{/each}</ul>
    {/if}
    {#if known.hidden && (!more.hidden || more.hidden.next)}
      <button class="quiet-action more" type="button" disabled={busy || loading} onclick={() => show('hidden')}>{more.hidden ? t.people.more : t.people.showHidden(known.hidden)}</button>
    {/if}
  {/if}
</main>
{#if naming}<Naming groups={naming} onclose={() => (naming = undefined)} />{:else}<Toast />{/if}

<style>
  main {
    padding: 8px 24px 100px 8px;
  }

  ul {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(128px, 1fr));
    margin: 0;
    padding: 0;
    gap: 26px 18px;
    list-style: none;
  }

  ul + ul {
    margin-top: 26px;
  }

  li > * {
    display: block;
    width: 100%;
    text-align: center;
    text-decoration: none;
  }

  li > :hover b {
    text-decoration: underline;
    text-underline-offset: 3px;
  }

  .face {
    display: block;
    aspect-ratio: 1;
    overflow: hidden;
    border-radius: 50%;
  }

  li > :hover .face {
    box-shadow: 0 0 0 3px var(--line);
  }

  b {
    display: block;
    margin-top: 10px;
    font: 600 18px/1.25 var(--title);
    overflow-wrap: anywhere;
  }

  .count {
    display: block;
    margin-top: 2px;
    color: var(--quiet);
    font-size: 15px;
  }

  .face + .count {
    margin-top: 8px;
  }

  header {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    margin: 44px 0 20px;
    gap: 8px 20px;
  }

  main > ul:empty + header {
    margin-top: 0;
  }

  .more {
    margin: 22px 0 0 -16px;
  }

  .help {
    max-width: 62ch;
    margin: 0 0 22px;
    color: var(--quiet);
  }

  .none {
    display: grid;
    max-width: 46ch;
    padding-top: 14vh;
    gap: 12px;
  }

  .none p {
    color: var(--quiet);
  }

  @media (max-width: 700px) {
    main {
      padding: 8px 12px 90px;
    }

    ul {
      grid-template-columns: repeat(auto-fill, minmax(96px, 1fr));
      gap: 20px 14px;
    }
  }
</style>
