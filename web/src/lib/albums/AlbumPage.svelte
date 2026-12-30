<!-- The photos of one album. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import Back from '../frame/Back.svelte';
  import Bar from '../frame/Bar.svelte';
  import { keepTrying } from '../keep-trying';
  import { period } from '../photos/dates';
  import Photos from '../photos/Photos.svelte';
  import { questionIn } from '../photos/question';
  import { sentence } from '../search/labels';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import { message } from '../ui/message.svelte';
  import AlbumForm from './AlbumForm.svelte';
  import { albumOf, type Album } from './api';

  let { id }: { id: string } = $props();

  let album = $state.raw<Album>();
  let failed = $state<'gone' | 'problem'>();
  /** The album as it was when somebody opened its settings. What they write there stays while the page counts photos. */
  let editing = $state.raw<Album>();

  $effect(() => keepTrying((signal) => albumOf(id, signal), (found) => (album = found), (why) => (failed = why)));

  const within = $derived(`?album=${id}${album?.order === 'hand' ? '&by-hand' : ''}`);

  /** Ends the last question for the album, whose answer would be too old. */
  let stop = () => {};
  $effect(() => () => stop());

  /** Photos have come or gone since, so the period can be another one too. */
  function counted(photos: number) {
    stop();
    if (album && photos !== album.photos) stop = keepTrying((signal) => albumOf(id, signal), (now) => (album = now), () => {});
  }

  function saved(now: Album) {
    stop();
    album = now;
    editing = undefined;
  }

  async function leave({ name }: Album) {
    await goto('/albums');
    message.say(t.albums.deleted(name));
  }
</script>

{#snippet back()}<Back href="/albums" label={t.albums.back} />{/snippet}
{#snippet end()}
  {#if album?.may.change}
    {#if !album.smart}<a class="quiet-action" href="/?for={id}" title={t.albums.addPhotos}><Icon name="plus" /><span class="words">{t.albums.addPhotos}</span></a>{/if}
    <button class="quiet-action" type="button" aria-label={t.albums.edit} title={t.albums.edit} onclick={() => (editing = album)}><Icon name="pencil" /></button>
  {/if}
{/snippet}

{#snippet about()}
  {#if album}
    {@const its = session.current?.memberships.find(({ library_id }) => library_id === album?.library)?.library_name}
    {@const fills = sentence(album.fills ?? [])}
    <p class="about">
      {#if album.photos}{t.photos.count(album.photos)}{#if album.from && album.until}, {period(album.from, album.until)}{/if}.{/if}
      {#if album.private}{t.albums.onlyYouSee}{:else if its}{t.albums.allSee(its)}{/if}
      {#if album.smart}{fills ? t.albums.fillsWith(fills) : t.albums.fillsItself}{/if}
    </p>
  {/if}
{/snippet}

{#if album}
  <!-- Another order is another list. -->
  {#key album.order}
    <Photos
      question={questionIn(within)} {within} {album} title={album.name} help={album.description} above={about} before={back} {end} oncount={counted}
      none={album.smart ? t.albums.emptySmart : t.albums.empty} noneHelp={album.smart ? t.albums.emptySmartHelp : t.albums.emptyHelp}
    />
  {/key}
  {#if editing}
    {@const present = editing}
    <AlbumForm album={present} onsaved={saved} ondeleted={() => leave(present)} onclose={() => (editing = undefined)} />
  {/if}
{:else}
  <Bar title={t.pages.albums} before={back} />
  {#if failed === 'gone'}<main><h2>{t.albums.gone}</h2><p>{t.albums.goneHelp}</p></main>
  {:else if failed}<main><p role="alert">{t.common.tryingAgain}</p></main>{/if}
{/if}

<style>
  main {
    display: grid;
    max-width: 46ch;
    padding: 14vh 12px 0;
    gap: 12px;
  }

  main p,
  .about {
    color: var(--quiet);
  }

  .about {
    padding: 0 8px 12px;
  }

  @media (max-width: 700px) {
    .about {
      padding-inline: 12px;
    }

    .words {
      display: none;
    }
  }
</style>
