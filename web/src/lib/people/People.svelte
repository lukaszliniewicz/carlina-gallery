<!-- Everybody who has a name, and the groups of faces that still need one. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import Bar from '../frame/Bar.svelte';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import Toast from '../ui/Toast.svelte';
  import { message } from '../ui/message.svelte';
  import { decide, everybody, others, unite, type Group, type People, type Person } from './api';
  import { keepUp, make } from './doing';
  import Doubt from './Doubt.svelte';
  import FacePicture from './FacePicture.svelte';
  import Join from './Join.svelte';
  import Naming from './Naming.svelte';
  import Tick from './Tick.svelte';

  type More = 'small' | 'hidden';
  type Opened = Partial<Record<More, { groups: Group[]; next?: string }>>;

  let known = $state.raw<People>();
  let problem = $state(false);
  /** The groups that are getting names, from the chosen one on */
  let naming = $state.raw<Group[]>();
  /** What is not on the page at first, as far as somebody has asked for it */
  let more = $state.raw<Opened>({});
  let later = $state.raw<string[]>([]);
  /** Those who are chosen, while somebody is choosing */
  let picked = $state.raw<Person[]>();
  /** Several who are the same person, as long as it is not clear what they are called */
  let joining = $state.raw<Person[]>();
  let busy = $state(false);
  let loading = $state(false);

  const doubt = $derived(known?.doubts.find(({ id }) => !later.includes(id)));
  const mayChoose = $derived([...(known?.people ?? []), ...(known?.groups ?? []), ...(more.small?.groups ?? [])].some(({ library }) => session.mayChange(library)));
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

  /** Nobody is in two libraries. */
  const fits = ({ library }: Person) => session.mayChange(library) && (!picked?.length || picked[0].library === library);
  const isPicked = ({ id }: Person) => picked?.some((one) => one.id === id) ?? false;
  const pick = (person: Person) => (picked = isPicked(person) ? picked?.filter(({ id }) => id !== person.id) : [...(picked ?? []), person]);

  async function together() {
    if (!picked) return;
    const people = picked;
    const [first, second] = people.filter(({ name }) => name);
    if (!first || second) {
      joining = people;
      return;
    }
    busy = true;
    if (await make(() => unite(people.map(({ id }) => id), { stays: first.id }), t.people.joined(first.name))) picked = undefined;
    busy = false;
  }

  function keys(event: KeyboardEvent) {
    if (event.key === 'Escape' && picked && !document.querySelector('dialog[open]')) picked = undefined;
  }

  async function answer(same: boolean) {
    if (!doubt) return;
    const { id, one, other } = doubt;
    if (same && one.name && other.name) {
      joining = [one, other];
      return;
    }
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

{#snippet choice(person: Person)}
  <button
    class="choice" type="button" aria-pressed={isPicked(person)} aria-label={t.people.choose(person.name || t.people.unnamed, t.photos.count(person.photos))}
    disabled={!fits(person)} onclick={() => pick(person)}
  >{@render who(person)}<span class="tick"><Tick on={isPicked(person)} /></span></button>
{/snippet}

{#snippet unnamed(groups: Group[])}
  <ul>
    {#each groups as group, index (group.id)}
      <li>{#if picked}{@render choice(group)}{:else}<button type="button" aria-label={t.people.nameThis(t.photos.count(group.photos))} onclick={() => (naming = groups.slice(index))}>{@render who(group)}</button>{/if}</li>
    {/each}
  </ul>
{/snippet}

<svelte:window onkeydown={keys} />

{#if picked}
  <div class="picked" role="toolbar" aria-label={t.people.chosen(picked.length)}>
    <button class="square" type="button" aria-label={t.common.cancel} title={t.common.cancel} onclick={() => (picked = undefined)}><Icon name="close" /></button>
    <strong aria-live="polite">{picked.length ? t.people.chosen(picked.length) : t.people.chooseSame}</strong>
    <button class="join" type="button" disabled={busy || picked.length < 2} onclick={together}><Icon name="people" />{t.people.join}</button>
  </div>
{/if}
<Bar title={t.pages.people} search>
  {#if mayChoose && !picked}<button class="quiet-action" type="button" onclick={() => (picked = [])}>{t.people.choosePeople}</button>{/if}
</Bar>
<main>
  {#if problem}<p class="form-message error" role="alert">{t.common.tryingAgain}</p>{/if}
  {#if known}
    {#if known.unsearched}<p class="help">{t.people.unsearched(known.unsearched)}</p>{/if}
    {#if doubt}<Doubt {doubt} {busy} onanswer={answer} onlater={() => (later = [...later, doubt.id])} />{/if}
    {#if !known.people.length && !known.groups.length && !known.small}
      <div class="none"><h2>{t.people.none}</h2><p>{t.people.noneHelp}</p></div>
    {/if}
    <ul>{#each known.people as person (person.id)}<li>{#if picked}{@render choice(person)}{:else}<a href="/people/{person.id}">{@render who(person)}</a>{/if}</li>{/each}</ul>
    {#if known.groups.length}
      {@const groups = known.groups}
      <header><h2>{t.people.unnamed}</h2>{#if !picked}<button class="secondary-action" type="button" onclick={() => (naming = groups)}>{t.people.nameThem}</button>{/if}</header>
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
{#if naming}<Naming groups={naming} onclose={() => (naming = undefined)} />
{:else if joining}
  <Join people={joining} onclose={(done) => {
    joining = undefined;
    if (done) picked = undefined;
  }} />
{:else}<Toast />{/if}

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

  .choice {
    position: relative;
  }

  .choice:disabled {
    opacity: 0.4;
  }

  .tick {
    position: absolute;
    top: 0;
    left: 0;
  }

  [aria-pressed='true'] .face {
    box-shadow: 0 0 0 4px var(--thistle);
  }

  .picked {
    position: fixed;
    inset: 0 0 auto var(--side);
    z-index: 6;
    display: flex;
    align-items: center;
    height: var(--bar);
    padding: 0 16px 0 8px;
    gap: 10px;
    color: var(--on-thistle);
    background: var(--thistle);
  }

  .picked strong {
    overflow: hidden;
    font: 600 22px/1.2 var(--title);
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .picked button {
    display: flex;
    flex: none;
    align-items: center;
    justify-content: center;
    min-width: 44px;
    min-height: 44px;
    gap: 8px;
    border-radius: 8px;
  }

  .picked button:hover {
    background: color-mix(in srgb, currentColor 16%, transparent);
  }

  .picked button:disabled {
    opacity: 0.6;
  }

  .picked button:focus-visible {
    outline-color: currentColor;
    outline-offset: -3px;
  }

  .picked .join {
    margin-left: auto;
    padding: 0 12px;
  }

  .face {
    display: block;
    aspect-ratio: 1;
    overflow: hidden;
    border-radius: 50%;
  }

  li > :hover:not([aria-pressed='true']) .face {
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
    .picked {
      padding: 0 4px;
      gap: 4px;
    }

    .picked strong {
      font-size: 18px;
    }

    main {
      padding: 8px 12px 90px;
    }

    ul {
      grid-template-columns: repeat(auto-fill, minmax(96px, 1fr));
      gap: 20px 14px;
    }
  }
</style>
