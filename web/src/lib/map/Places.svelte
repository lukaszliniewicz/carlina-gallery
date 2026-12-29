<!-- Where the photos were taken, by name and on a map. On a phone there is only room for one of the two. -->
<script lang="ts">
  import { goto, snapshot } from '$app/navigation';
  import { page } from '$app/state';
  import { untrack } from 'svelte';
  import Bar from '../frame/Bar.svelte';
  import { keepTrying } from '../keep-trying';
  import type { Photo } from '../photos/api';
  import { PhotoList } from '../photos/list.svelte';
  import { addressOf, remember } from '../search/labels';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Toast from '../ui/Toast.svelte';
  import Viewer from '../viewer/Viewer.svelte';
  import { boxOf, chosenStyle, selectionIn, towns, type Box, type Group, type Town } from './api';
  import PhotoMap, { type Camera } from './PhotoMap.svelte';
  import PlaceNames from './PlaceNames.svelte';

  let style = $state<string>();
  let problems = $state({ style: false, towns: false });
  let known = $state.raw<Town[]>();
  /** On a phone, whether the names are there instead of the map */
  let named = $state(false);
  let whole = $state.raw<number[]>([]);
  let camera = $state.raw<Camera>();
  let seen = $state.raw<{ photos: number; box: Box }>();
  let map = $state<ReturnType<typeof PhotoMap>>();

  $effect(() => keepTrying(chosenStyle, (found) => {
    problems.style = false;
    style = found;
  }, () => (problems.style = true)));
  $effect(() => keepTrying(towns, (found) => {
    problems.towns = false;
    for (const { id, name, region } of found) {
      remember({ condition: { place: id }, label: name });
      if (region) remember({ condition: { place: region.id }, label: region.name });
    }
    known = found;
  }, () => (problems.towns = true)));

  // The way back leads to the same part of the world, and to the same names.
  snapshot<{ camera?: Camera; named: boolean; whole?: number[] }>({
    id: 'map', capture: () => ({ camera, named, whole }), restore: (before) => ({ camera, named, whole = [] } = before)
  });

  const addressOfBox = (box: Box) => addressOf('/', [['area', box.join()]]);

  /** One photo opens above the map, and several are a page of their own. */
  const opened = $derived(page.shallow?.url.pathname.startsWith('/photo/') ? page.shallow : undefined);
  /** The part of the map that the photo is from. It is in the address, because the browser's own way forward leads there again. */
  const within = $derived(opened?.url.searchParams.get('area') ?? '');
  let list = $state.raw<PhotoList>();

  function open({ photos, photo, box }: Group) {
    if (photos > 1) void goto(addressOfBox(box));
    else look(photo, box.join());
  }

  const look = ({ id }: Photo, area: string, replace = false) => void goto(`/photo/${id}${addressOf('', [['area', area]])}`, { shallow: true, replace });

  $effect(() => {
    const box = boxOf(within);
    if (!box) return;
    const photos = new PhotoList({ selection: selectionIn(box) });
    list = photos;
    void untrack(() => photos.refresh());
    return () => {
      photos.close();
      list = undefined;
      // The photo may have another place now, or be in the trash.
      void map?.refresh();
    };
  });

  const mayChoose = $derived(session.current?.user.system_role === 'admin');
</script>

<Bar title={t.pages.places} search>
  {#if style && known?.length}<button class="quiet-action switch" type="button" onclick={() => (named = !named)}>{named ? t.places.onMap : t.places.asList}</button>{/if}
</Bar>
<main class={{ beside: style, named }}>
  {#if problems.style || problems.towns}<p class="form-message error" role="alert">{t.common.tryingAgain}</p>{/if}
  {#if style === '' && known?.length}
    <p class="none">
      {t.places.none} {#if mayChoose}{t.places.noneHelp} <a class="text-action" href="/settings/map">{t.places.choose}</a>{:else}{t.places.noneHelpOthers}{/if}
    </p>
  {/if}
  {#if known && (style !== undefined || problems.style)}
    <div class="names">
      {#if known.length}<PlaceNames towns={known} bind:whole />{:else}<h2>{t.places.nowhere}</h2><p>{t.places.nowhereHelp}</p>{/if}
    </div>
  {/if}
  {#if style}
    <div class="world">
      <PhotoMap bind:this={map} bind:camera {style} onopen={open} onseen={(now) => (seen = now)} />
      {#if seen?.photos}<a href={addressOfBox(seen.box)}>{t.places.show(seen.photos)}</a>{/if}
    </div>
  {/if}
</main>
{#if opened?.params?.id && list}<Viewer {list} id={opened.params.id} onstay={(photo) => look(photo, within, true)} onclose={() => history.back()} />{:else}<Toast />{/if}

<style>
  main {
    max-width: 1100px;
    padding: 8px 24px 100px 8px;
  }

  .none,
  .names p {
    max-width: 62ch;
    color: var(--quiet);
  }

  .none {
    margin-bottom: 24px;
  }

  /* With a map, the page is as high as the screen, and the names scroll beside it. */
  .beside {
    display: grid;
    grid-template: minmax(0, 1fr) / 320px minmax(0, 1fr);
    max-width: none;
    height: calc(100dvh - var(--bar));
    padding: 0;
    gap: 12px;
  }

  .beside .form-message {
    grid-column: 1 / -1;
  }

  .beside .names {
    padding: 4px 12px 40px 8px;
    overflow-y: auto;
  }

  .world {
    position: relative;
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

  .switch {
    display: none;
  }

  @media (max-width: 700px) {
    main {
      padding: 8px 12px 90px;
    }

    .switch {
      display: inline-flex;
    }

    .beside {
      grid-template: minmax(0, 1fr) / minmax(0, 1fr);
      height: calc(100dvh - var(--bar) - 64px - env(safe-area-inset-bottom));
    }

    .beside.named .world,
    .beside:not(.named) .names {
      display: none;
    }

    .beside .names {
      padding-inline: 12px;
    }
  }
</style>
