<!--
  The sidebar with the places of the gallery. The settings and the folders have a list of their own beside them, and where
  there is no room for both, that list takes their place. A phone has the places at its lower edge.
-->
<script lang="ts">
  import { MediaQuery } from 'svelte/reactivity';
  import { page } from '$app/state';
  import { isNarrow, setNarrow } from '../appearance';
  import Tree from '../folders/Tree.svelte';
  import { session } from '../session.svelte';
  import SettingsList from '../settings/SettingsList.svelte';
  import { t } from '../text';
  import Icon, { type IconName } from '../ui/Icon.svelte';
  import Thistle from '../ui/Thistle.svelte';

  const places = $derived<{ address: string; name: string; icon: IconName }[]>([
    { address: '/', name: t.pages.photos, icon: 'photos' },
    { address: '/favourites', name: t.pages.favourites, icon: 'heart' },
    { address: '/albums', name: t.pages.albums, icon: 'album' },
    ...(session.config?.people ? [{ address: '/people', name: t.pages.people, icon: 'people' as const }] : []),
    { address: '/folders', name: t.pages.folders, icon: 'folder' },
    { address: '/places', name: t.pages.places, icon: 'place' },
    { address: '/trash', name: t.pages.trash, icon: 'trash' },
    { address: '/settings', name: t.pages.settings, icon: 'settings' }
  ]);
  /** An album is still among the albums. */
  const here = $derived(`/${page.url.pathname.split('/')[1]}`);
  const column = $derived(here === '/settings' || here === '/folders' ? here.slice(1) : undefined);
  /** Its pages show the lists themselves. */
  const phone = new MediaQuery('(max-width: 700px)');
  let narrow = $state(isNarrow());
  /** Where somebody was before the list took the place of the others. */
  let before = $state('/');

  $effect.pre(() => {
    if (!column) {
      before = page.url.pathname + page.url.search;
      return;
    }
    document.documentElement.dataset.column = column;
    return () => delete document.documentElement.dataset.column;
  });

  function toggle() {
    narrow = !narrow;
    setNarrow(narrow);
  }
</script>

<div class={['side', { column }]}>
  <nav class={['places', { many: places.length > 7 }]} aria-label={t.pages.main}>
    <a class="home" href="/" aria-label={t.gallery}><Thistle /><b>Carlina</b></a>
    {#each places as { address, name, icon } (address)}
      <a class={['place', icon]} href={address} aria-current={here === address ? 'page' : undefined}><Icon name={icon} />{name}</a>
    {/each}
    <button class="place width" type="button" onclick={toggle}><Icon name="side" />{narrow ? t.pages.wider : t.pages.narrower}</button>
  </nav>
  {#if column && !phone.current}
    <div class="list">
      <a class="back" href={before}><Icon name="back" />{t.pages.back}</a>
      {#if column === 'settings'}<SettingsList />{:else}<Tree />{/if}
    </div>
  {/if}
</div>

<style>
  .side {
    position: fixed;
    inset: 0 auto 0 0;
    z-index: 5;
    display: flex;
    width: var(--side);
    background: var(--ground);
  }

  a {
    text-decoration: none;
  }

  /* Whether there is room for whole lines depends on the width of the places alone. */
  .places {
    display: flex;
    flex-direction: column;
    width: var(--places);
    overflow-y: auto;
    padding: 14px 10px;
    gap: 2px;
    container: places / inline-size;
  }

  .home {
    display: flex;
    flex: none;
    align-items: center;
    padding: 4px 10px 18px;
    gap: 10px;
    font: 600 20px/1 var(--title);
  }

  .place {
    display: flex;
    flex: none;
    align-items: center;
    min-height: 44px;
    padding: 0 12px;
    gap: 12px;
    border-radius: 8px;
  }

  .place:hover {
    background: var(--panel);
  }

  .place[aria-current] {
    color: var(--thistle);
    background: var(--thistle-soft);
    font-weight: 600;
  }

  .trash {
    margin-top: auto;
  }

  .width {
    color: var(--quiet);
  }

  /* A narrow one is all there is room for beside the list. */
  .column .width {
    display: none;
  }

  .list {
    display: flex;
    flex-direction: column;
    width: var(--column);
    overflow-y: auto;
    padding: 14px 12px 24px;
    border-inline: 1px solid var(--line);
  }

  .back {
    display: none;
  }

  @container places (max-width: 120px) {
    .home {
      justify-content: center;
      padding: 4px 0 14px;
    }

    .home b {
      display: none;
    }

    .place {
      flex-direction: column;
      justify-content: center;
      min-height: 58px;
      margin-inline: -4px;
      padding: 0;
      gap: 3px;
      font-size: 14px;
    }
  }

  @media (max-width: 1120px) {
    .column .places,
    .width {
      display: none;
    }

    .list {
      border-left: 0;
    }

    .back {
      display: flex;
      align-items: center;
      min-height: 44px;
      margin-bottom: 14px;
      padding: 0 12px;
      gap: 12px;
      border-radius: 8px;
      font-weight: 600;
    }

    .back:hover {
      background: var(--panel);
    }
  }

  @media (max-width: 700px) {
    .side {
      inset: auto 0 0;
      width: auto;
      border-top: 1px solid var(--line);
    }

    .places,
    .column .places {
      display: flex;
      flex-direction: row;
      width: 100%;
      padding: 4px 4px calc(4px + env(safe-area-inset-bottom));
    }

    /* These are in the person's own menu. A phone has room for five. */
    .home,
    .trash,
    .settings,
    .many .folder {
      display: none;
    }

    .place {
      flex: 1;
      flex-direction: column;
      justify-content: center;
      min-height: 54px;
      margin: 0;
      padding: 0;
      gap: 3px;
      font-size: 13px;
    }
  }
</style>
