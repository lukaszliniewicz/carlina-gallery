<!-- Where the photos were taken: the places with most of them by name, and all of them on a map. -->
<script lang="ts">
  import { goto, snapshot } from '$app/navigation';
  import { page } from '$app/state';
  import Bar from '../frame/Bar.svelte';
  import type { Photo } from '../photos/api';
  import { suggestions, type Suggestion } from '../photos/changes';
  import { PhotoList } from '../photos/list.svelte';
  import { addressOf, conditionOf, remember } from '../search/labels';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Toast from '../ui/Toast.svelte';
  import Viewer from '../viewer/Viewer.svelte';
  import { chosenStyle, selectionIn, type Box, type Group } from './api';
  import PhotoMap, { type Camera } from './PhotoMap.svelte';

  let style = $state<string>();
  let problem = $state(false);
  let frequent = $state.raw<Suggestion[]>([]);
  let camera = $state.raw<Camera>();
  let seen = $state.raw<{ photos: number; box: Box }>();
  let map = $state<ReturnType<typeof PhotoMap>>();

  $effect(() => {
    const under = new AbortController();
    chosenStyle(under.signal).then((found) => (style = found), () => (problem = !under.signal.aborted));
    // Without these names there is still the map.
    suggestions('', { kind: 'place' }, under.signal).then((found) => {
      found.forEach(remember);
      frequent = found;
    }, () => {});
    return () => under.abort();
  });

  // The way back leads to the same part of the world.
  snapshot<Camera | undefined>({ id: 'map', capture: () => camera, restore: (before) => (camera = before) });

  const addressOfBox = (box: Box) => addressOf('/photos', [['area', box.join()]]);

  /** One photo opens above the map, and several are a page of their own. */
  let single = $state.raw<{ list: PhotoList; within: string }>();
  const opened = $derived(page.shallow?.url.pathname.startsWith('/photo/') ? page.shallow.params?.id : undefined);

  function open({ photos, photo, box }: Group) {
    if (photos > 1) return void goto(addressOfBox(box));
    single?.list.close();
    single = { list: new PhotoList({ selection: selectionIn(box) }), within: addressOf('', [['area', box.join()]]) };
    void single.list.refresh();
    look(photo);
  }

  const look = ({ id }: Photo, replace = false) => void goto(`/photo/${id}${single!.within}`, { shallow: true, replace });

  const above = $derived(!!opened);
  $effect(() => {
    if (above) return () => {
      single?.list.close();
      single = undefined;
      // The photo may have another place now, or be in the trash.
      void map?.refresh();
    };
  });

  const mayChoose = $derived(session.current?.memberships.some(({ role }) => role === 'owner'));
</script>

<Bar title={t.pages.places} search />
<main>
  {#if frequent.length}
    <ul>
      {#each frequent as { label, photos, condition } (label + JSON.stringify(condition))}
        {@const found = conditionOf(condition)}
        {#if found}<li><a href={addressOf('/photos', [found])}>{label}{#if photos}<small>{photos.toLocaleString('en-GB')}</small>{/if}</a></li>{/if}
      {/each}
    </ul>
  {/if}
  {#if problem}<p class="form-message error" role="alert">{t.common.loadProblem}</p>{/if}
  {#if style}
    <div class="world">
      <PhotoMap bind:this={map} bind:camera {style} onopen={open} onseen={(photos, box) => (seen = { photos, box })} />
      {#if seen?.photos}<a href={addressOfBox(seen.box)}>{t.places.show(seen.photos)}</a>{/if}
    </div>
  {:else if style === ''}
    <div class="none">
      <h2>{t.places.none}</h2>
      <p>{mayChoose ? t.places.noneHelp : t.places.noneHelpOthers}</p>
      {#if mayChoose}<a class="primary-action" href="/settings/map">{t.places.choose}</a>{/if}
    </div>
  {/if}
</main>
{#if opened && single}<Viewer list={single.list} id={opened} onstay={(photo) => look(photo, true)} onclose={() => history.back()} />{:else}<Toast />{/if}

<style>
  main {
    display: flex;
    flex-direction: column;
    height: calc(100dvh - var(--bar));
    gap: 12px;
  }

  ul {
    display: flex;
    flex: none;
    margin: 0;
    padding: 0 8px;
    overflow-x: auto;
    gap: 8px;
    list-style: none;
    scrollbar-width: none;
  }

  li {
    flex: none;
  }

  li a {
    display: flex;
    align-items: center;
    min-height: 44px;
    padding: 0 16px;
    gap: 8px;
    border-radius: 22px;
    background: var(--panel);
    text-decoration: none;
    white-space: nowrap;
  }

  li a:hover {
    background: var(--press);
  }

  small {
    color: var(--quiet);
  }

  .form-message {
    margin: 0 12px;
  }

  .world {
    position: relative;
    flex: 1;
    min-height: 0;
  }

  .world > a {
    position: absolute;
    top: 10px;
    left: 10px;
    padding: 10px 16px;
    border-radius: 8px;
    background: var(--ground);
    box-shadow: var(--shade);
    text-decoration: none;
  }

  .world > a:hover {
    background: var(--panel);
  }

  .none {
    display: grid;
    max-width: 46ch;
    padding: 12vh 8px 0;
    gap: 12px;
    justify-items: start;
  }

  .none p {
    color: var(--quiet);
  }

  @media (max-width: 700px) {
    main {
      height: calc(100dvh - var(--bar) - 64px - env(safe-area-inset-bottom));
    }

    .none {
      padding-inline: 12px;
    }
  }
</style>
