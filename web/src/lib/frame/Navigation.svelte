<script lang="ts">
  import { page } from '$app/state';
  import { session } from '../session.svelte';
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
    { address: '/trash', name: t.pages.trash, icon: 'trash' }
  ]);
  /** An album is still among the albums. */
  const here = $derived(`/${page.url.pathname.split('/')[1]}`);
</script>

<nav class={{ many: places.length > 6 }} aria-label={t.pages.main}>
  <a class="home" href="/" aria-label={t.gallery}><Thistle /><b>Carlina</b></a>
  {#each places as { address, name, icon } (address)}
    <a
      class={['place', icon]} href={address} aria-current={here === address ? 'page' : undefined}
    ><Icon name={icon} />{name}</a>
  {/each}
</nav>

<style>
  nav {
    position: fixed;
    inset: 0 auto 0 0;
    z-index: 5;
    display: flex;
    flex-direction: column;
    width: var(--side);
    padding: 14px 10px;
    gap: 2px;
    background: var(--ground);
  }

  a {
    text-decoration: none;
  }

  .home {
    display: flex;
    align-items: center;
    padding: 4px 10px 18px;
    gap: 10px;
    font: 600 20px/1 var(--title);
  }

  .place {
    display: flex;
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

  @media (max-width: 1120px) {
    nav {
      padding: 12px 6px;
    }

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
      padding: 0;
      gap: 3px;
      font-size: 14px;
    }
  }

  @media (max-width: 700px) {
    nav {
      inset: auto 0 0;
      flex-direction: row;
      width: auto;
      padding: 4px 4px calc(4px + env(safe-area-inset-bottom));
      border-top: 1px solid var(--line);
    }

    /* These are in the person's own menu. A phone has room for five. */
    .home,
    .trash,
    .many .folder {
      display: none;
    }

    .place {
      flex: 1;
      min-height: 54px;
      font-size: 13px;
    }
  }
</style>
