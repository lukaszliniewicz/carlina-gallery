<script lang="ts">
  import { goto } from '$app/navigation';
  import Bar from '../frame/Bar.svelte';
  import { keepTrying } from '../keep-trying';
  import { period } from '../photos/dates';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import Toast from '../ui/Toast.svelte';
  import AlbumForm from './AlbumForm.svelte';
  import { albums, type Album } from './api';
  import Cover from './Cover.svelte';

  let known = $state.raw<Album[]>();
  let problem = $state(false);
  let creating = $state(false);

  $effect(() => {
    return keepTrying(albums, (found) => {
      known = found;
      problem = false;
    }, () => (problem = true));
  });
</script>

<Bar title={t.pages.albums} search>
  <button class="quiet-action" type="button" title={t.albums.create} onclick={() => (creating = true)}><Icon name="plus" /><span class="words">{t.albums.create}</span></button>
</Bar>
<main>
  {#if problem}<p class="form-message error" role="alert">{t.common.tryingAgain}</p>{/if}
  {#if known && !known.length}
    <div class="none"><h2>{t.albums.none}</h2><p>{t.albums.noneHelp}</p></div>
  {/if}
  <ul>
    {#each known ?? [] as album (album.id)}
      <li>
        <a href="/albums/{album.id}">
          <Cover photos={album.cover} />
          <b>{album.name}</b>
          <span>
            {album.unavailable ? t.albums.unavailable : t.photos.count(album.photos)}{#if album.from && album.until}, {period(album.from, album.until)}{/if}
          </span>
          {#if album.private || album.smart}
            <span class="kind">
              {#if album.private}<span><Icon name="lock" />{t.albums.onlyYou}</span>{/if}
              {#if album.smart}<span><Icon name="search" />{t.albums.smart}</span>{/if}
            </span>
          {/if}
        </a>
      </li>
    {/each}
  </ul>
</main>
<Toast />
{#if creating}<AlbumForm near={known?.find(({ photos }) => photos)?.library} onsaved={({ id }) => void goto(`/albums/${id}`)} onclose={() => (creating = false)} />{/if}

<style>
  main {
    padding: 8px 24px 100px 8px;
  }

  ul {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(230px, 1fr));
    margin: 0;
    padding: 0;
    gap: 28px 18px;
    list-style: none;
  }

  a {
    display: block;
    text-decoration: none;
  }

  a:hover b {
    text-decoration: underline;
    text-underline-offset: 3px;
  }

  b {
    display: block;
    margin-top: 10px;
    font: 600 18px/1.25 var(--title);
    overflow-wrap: anywhere;
  }

  a > :global(.cover) {
    width: 100%;
  }

  a > span:not(:global(.cover)) {
    display: block;
    color: var(--quiet);
    font-size: 15px;
  }

  .kind {
    margin-top: 4px;
  }

  .kind span {
    display: inline-flex;
    align-items: center;
    margin-right: 12px;
    gap: 5px;
  }

  .kind :global(svg) {
    width: 16px;
    height: 16px;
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
      grid-template-columns: 1fr 1fr;
      gap: 22px 12px;
    }

    .words {
      display: none;
    }
  }
</style>
