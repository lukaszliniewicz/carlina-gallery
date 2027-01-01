<!-- While photos are chosen, this takes the place of the bar. On a phone, the actions are at the lower edge. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import { changeAlbum, type Album } from '../albums/api';
  import Start, { sayBegun } from '../descriptions/Start.svelte';
  import { change, mostPhotos, sort, type Person } from '../people/api';
  import { make } from '../people/doing';
  import { addressOf } from '../search/labels';
  import { session } from '../session.svelte';
  import { locale, t } from '../text';
  import Icon, { type IconName } from '../ui/Icon.svelte';
  import Menu from '../ui/Menu.svelte';
  import { message } from '../ui/message.svelte';
  import { act, download } from './actions';
  import { detailsOf } from './api';
  import Asking, { type Question } from './Asking.svelte';
  import type { Chosen } from './chosen.svelte';
  import type { PhotoList } from './list.svelte';
  import { isTrash } from './question';

  let { list, chosen, title, album, person, collect, placing = $bindable(), onend }: {
    list: PhotoList;
    chosen: Chosen;
    /** What the page is called */
    title: string;
    album?: Album;
    person?: Person;
    collect?: Album;
    /** The photos are being moved within their album. */
    placing: boolean;
    /** Moves them to its end. */
    onend: () => void;
  } = $props();

  let asking = $state<Question>();
  let describing = $state(false);
  let busy = $state(false);

  const roles = $derived((session.current?.memberships ?? []).map(({ role }) => role));
  const mayChange = $derived(roles.some((role) => role !== 'viewer'));
  const trashed = $derived(isTrash(list.question));
  const mine = $derived(album?.may.change && !album.smart ? album : undefined);

  /** Often there is more to do with the same photos, so they stay chosen unless they are gone from here. */
  async function run(action: () => Promise<boolean>, gone = false) {
    if (busy) return;
    busy = true;
    const release = chosen.release();
    try {
      if ((await action()) && gone) release();
    } finally {
      busy = false;
    }
  }

  const onlyFavourites = $derived(JSON.stringify(list.question.selection ?? {}).includes('"favourite":"mine"'));
  const loved = $derived(onlyFavourites || (chosen.count > 0 && chosen.known().every((photo) => photo.favourite)));
  const favourite = () => {
    const on = !loved;
    return run(() => act(list, chosen, [{ favourite: on }], (photos) => t.done.favourite(photos, on)), onlyFavourites);
  };
  const trash = () => run(() => act(list, chosen, [{ trash: true }], t.done.trash), true);
  const restore = () => run(() => act(list, chosen, [{ restore: true }], t.done.restore), true);
  const save = () => run(async () => {
    await download(chosen);
    return true;
  });
  const takeOut = (from: Album) => run(() => act(list, chosen, [{ remove_from_album: from.id }], t.done.outOfAlbum), true);
  const cover = (of: Album) => run(async () => {
    const done = await changeAlbum(of.id, { cover: chosen.one() }).then(() => true, () => false);
    message.say(done ? t.done.cover : t.done.problem);
    return done;
  });
  const named = $derived(person?.name && session.mayChange(person.library) ? person : undefined);
  const notIn = ({ id, name }: Person) => run(() => {
    const which = chosen.which();
    return make(() => sort(id, { not_in: 'photos' in which ? which.photos : [] }), t.people.notIn(t.photos.count(chosen.count), name));
  }, true);
  const face = ({ id }: Person) => run(() => make(() => change(id, { cover: chosen.one() }), t.people.newCover));
  /** Each library has its own people. */
  function addPerson() {
    if (chosen.count > mostPhotos) message.say(t.people.tooManyPhotos(t.photos.count(mostPhotos)));
    else if (new Set(chosen.known().map(({ library }) => library)).size > 1) message.say(t.people.severalLibraries);
    else asking = 'person';
  }
  const add = (to: Album) => run(async () => {
    if (!(await act(list, chosen, [{ add_to_album: to.id }], (photos) => t.done.album(photos, to.name)))) return false;
    await goto(`/albums/${to.id}`);
    return true;
  });

  const alone = $derived(!trashed && !chosen.everything && chosen.count === 1 ? chosen.one() : undefined);
  /** The chosen photo, if the gallery can find others that are like it. */
  let comparable = $state<string>();
  $effect(() => {
    const id = alone;
    if (!id) return;
    const under = new AbortController();
    detailsOf(id, under.signal).then(({ may }) => { if (may.like && !under.signal.aborted) comparable = id; }, () => {});
    return () => under.abort();
  });
  async function findAlike(id: string) {
    await goto(addressOf('/', [['like', id]]));
  }

  type Button = {
    icon: IconName; name: string; title: string; run: () => void;
    /** Whether this person may do it here. */
    when?: boolean;
    /** Not needed often enough for a place in the bar. */
    rare?: boolean;
  };
  const buttons = $derived(([
    { icon: 'restore', name: t.actions.restore, title: t.actions.restoreLong, run: restore, when: trashed },
    ...(trashed ? [] : [
      { icon: 'heart', name: t.actions.favourite, title: loved ? t.actions.noFavouriteLong : t.actions.favourite, run: favourite },
      { icon: 'album', name: t.actions.album, title: t.actions.albumLong, run: () => (asking = 'album') },
      { icon: 'tag', name: t.actions.tags, title: t.actions.tagsLong, run: () => (asking = 'tags'), when: mayChange },
      { icon: 'download', name: t.actions.download, title: t.actions.downloadLong, run: save },
      { icon: 'date', name: t.actions.date, title: t.actions.dateLong, run: () => (asking = 'date'), when: mayChange, rare: Boolean(mine) },
      { icon: 'place', name: t.actions.place, title: t.actions.placeLong, run: () => (asking = 'place'), when: session.mayPlace(), rare: Boolean(mine) },
      { icon: 'search', name: t.search.similar, title: t.search.similar, run: () => void (alone && findAlike(alone)), when: Boolean(alone) && comparable === alone, rare: true },
      { icon: 'person', name: t.people.add, title: t.people.add, run: addPerson, when: mayChange && Boolean(session.config?.people) && !chosen.everything, rare: true },
      { icon: 'folder', name: t.actions.folder, title: t.actions.folderLong, run: () => (asking = 'folder'), when: mayChange && Boolean(session.config?.manage_files), rare: true },
      { icon: 'words', name: t.actions.describe, title: t.actions.describeLong, run: () => (describing = true), when: mayChange && !trashed, rare: true },
      ...(mine ? [
        { icon: 'remove', name: t.actions.takeOut, title: t.actions.takeOutLong, run: () => takeOut(mine) },
        { icon: 'move', name: t.actions.move, title: t.actions.move, run: () => (placing = true), when: mine.order === 'hand' && !chosen.everything, rare: true },
        { icon: 'photos', name: t.actions.cover, title: t.actions.cover, run: () => cover(mine), when: chosen.count === 1 && Boolean(chosen.one()), rare: true }
      ] satisfies Button[] : []),
      ...(named ? [
        { icon: 'remove', name: t.people.not(named.name), title: t.people.not(named.name), run: () => notIn(named), when: !chosen.everything, rare: true },
        { icon: 'people', name: t.people.useFace, title: t.people.useFace, run: () => face(named), when: chosen.count === 1 && Boolean(chosen.one()), rare: true }
      ] satisfies Button[] : []),
      { icon: 'trash', name: t.actions.trash, title: t.actions.trashLong, run: trash, when: mayChange, rare: Boolean(mine) }
    ] satisfies Button[])
  ] satisfies Button[] as Button[]).filter(({ when = true }) => when));

  function end() {
    if (placing) placing = false;
    else chosen.clear();
  }

  const choosing = $derived(chosen.count > 0);
  // On a phone, the way back ends the choice before it leaves the page, as far as the browser offers that.
  $effect(() => {
    if (!choosing || !('CloseWatcher' in window)) return;
    void placing; // Each watcher is for one time.
    const watcher = new CloseWatcher();
    watcher.onclose = end;
    return () => watcher.destroy();
  });

  function keys(event: KeyboardEvent) {
    if (event.altKey || document.querySelector('dialog[open]')) return;
    if (event.target instanceof Element && event.target.closest('input, textarea, select')) return;
    if (event.key === 'a' && (event.ctrlKey || event.metaKey) && list.total) {
      event.preventDefault();
      chosen.all();
    } else if (!chosen.count || event.ctrlKey || event.metaKey) return;
    else if (event.key === 'Escape') {
      event.preventDefault();
      end();
    }
    // In an album, this key could just as well mean the album. So there it does nothing.
    else if (event.key === 'Delete' && mayChange && !trashed && !album && !collect) void trash();
  }
</script>

<svelte:window onkeydown={keys} />

{#if chosen.count}
  <div class="picked" role="toolbar" aria-label={t.actions.chosen}>
    {#if placing}
      <button class="square" type="button" aria-label={t.common.cancel} title={t.common.cancel} onclick={() => (placing = false)}><Icon name="close" /></button>
      <strong role="status">{t.actions.before}</strong>
      <button class="all" type="button" onclick={onend}>{t.actions.toEnd}</button>
    {:else}
      <button class="square" type="button" aria-label={t.actions.clear} title={t.actions.clear} onclick={() => chosen.clear()}><Icon name="close" /></button>
      <strong aria-live="polite">{t.actions.count(t.photos.count(chosen.count))}</strong>
      {#if !chosen.everything && list.total > chosen.count}
        <button class="all" type="button" onclick={() => chosen.all()}>{t.actions.all(list.total.toLocaleString(locale))}</button>
      {/if}
      <div class="actions">
        {#if collect}
          <button class="wordy" type="button" disabled={busy} onclick={() => add(collect)}><Icon name="album" /><span>{t.actions.addTo(collect.name)}</span></button>
        {:else}
          {#each buttons.filter(({ rare }) => !rare) as { icon, name, title, run: action } (icon)}
            <button type="button" {title} aria-label={title} disabled={busy} onclick={action}><Icon name={icon} /><span>{name}</span></button>
          {/each}
          {#if buttons.some(({ rare }) => rare)}
            <button type="button" title={t.actions.more} aria-label={t.actions.more} popovertarget="more-actions"><Icon name="more" /><span class="small">{t.actions.more}</span></button>
          {/if}
        {/if}
      </div>
    {/if}
  </div>
  <div class="at-the-bottom"><Menu id="more-actions" entries={buttons.filter(({ rare }) => rare)} disabled={busy} /></div>
{/if}
{#if describing}
  <Start
    which={chosen.which()} title={chosen.everything ? title : t.photos.count(chosen.count)} onclose={() => (describing = false)}
    onstarted={(entry) => {
      describing = false;
      chosen.clear();
      sayBegun(entry);
    }}
  />
{/if}
{#if asking}
  <Asking
    question={asking} {list} target={chosen} count={chosen.count} photos={chosen.known()}
    onchanged={() => void chosen.settle()}
    onclose={(done) => {
      // They can be in a folder that this page does not show.
      if (done && asking === 'folder') chosen.clear();
      asking = undefined;
    }}
  />
{/if}

<style>
  .picked {
    position: fixed;
    inset: 0 0 auto var(--side);
    z-index: 6;
    display: flex;
    align-items: center;
    height: var(--bar);
    padding: 0 16px 0 8px;
    gap: 4px;
    color: var(--on-thistle);
    background: var(--thistle);
  }

  strong {
    margin-left: 6px;
    overflow: hidden;
    font: 600 22px/1.2 var(--title);
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  button {
    display: flex;
    flex: none;
    align-items: center;
    justify-content: center;
    min-width: 44px;
    min-height: 44px;
    padding: 0 12px;
    gap: 8px;
    border-radius: 8px;
    white-space: nowrap;
  }

  button:hover {
    background: color-mix(in srgb, currentColor 16%, transparent);
  }

  button:disabled {
    opacity: 0.6;
  }

  button:focus-visible {
    outline-color: currentColor;
    outline-offset: -3px;
  }

  .square {
    padding: 0;
  }

  .all {
    margin-left: 6px;
    text-decoration: underline;
    text-underline-offset: 3px;
  }

  .actions {
    display: flex;
    margin-left: auto;
    gap: 2px;
  }

  /* On a phone, the actions could not leave a container for the lower edge. */
  @media (min-width: 701px) {
    .picked {
      container-type: inline-size;
    }
  }

  @container (max-width: 1172px) {
    .actions button:not(.wordy) {
      padding: 0;
    }

    .actions button:not(.wordy) span {
      display: none;
    }
  }

  @media (max-width: 700px) {
    .picked {
      padding: 0 4px;
    }

    strong {
      font-size: 19px;
    }

    .all {
      margin-left: auto;
    }

    /* Over the navigation */
    .actions {
      position: fixed;
      inset: auto 0 0;
      z-index: 6;
      justify-content: space-around;
      height: calc(63px + env(safe-area-inset-bottom));
      padding-bottom: env(safe-area-inset-bottom);
      background: var(--thistle);
    }

    .actions button {
      flex: auto;
      min-width: 0;
      min-height: 62px;
    }

    .actions button:not(.wordy) {
      flex-direction: column;
      padding: 0;
      gap: 3px;
      font-size: 12px;
    }

    .actions button:not(.wordy) span {
      display: block;
    }

    .wordy span {
      overflow: hidden;
      text-overflow: ellipsis;
    }
  }
</style>
