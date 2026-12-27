<!-- The photos of one album. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import Back from '../frame/Back.svelte';
  import Bar from '../frame/Bar.svelte';
  import { keepTrying } from '../keep-trying';
  import Photos from '../photos/Photos.svelte';
  import { questionIn } from '../photos/question';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import { message } from '../ui/message.svelte';
  import AlbumForm from './AlbumForm.svelte';
  import { albumOf, type Album } from './api';

  let { id }: { id: string } = $props();

  let album = $state.raw<Album>();
  let failed = $state<'gone' | 'problem'>();
  let editing = $state(false);

  $effect(() => keepTrying((signal) => albumOf(id, signal), (found) => (album = found), (why) => (failed = why)));

  const within = $derived(`?album=${id}${album?.order === 'hand' ? '&by-hand' : ''}`);

  async function leave({ name }: Album) {
    await goto('/albums');
    message.say(t.albums.deleted(name));
  }
</script>

{#snippet back()}<Back href="/albums" label={t.albums.back} />{/snippet}
{#snippet end()}
  {#if album?.may.change}
    {#if !album.smart}<a class="quiet-action" href="/?for={id}" title={t.albums.addPhotos}><Icon name="plus" /><span class="words">{t.albums.addPhotos}</span></a>{/if}
    <button class="quiet-action" type="button" aria-label={t.albums.edit} title={t.albums.edit} onclick={() => (editing = true)}><Icon name="pencil" /></button>
  {/if}
{/snippet}

{#if album}
  <!-- Another order is another list. -->
  {#key album.order}
    <Photos
      question={questionIn(within)} {within} {album} title={album.name} help={album.description} before={back} {end}
      none={album.smart ? t.albums.emptySmart : t.albums.empty} noneHelp={album.smart ? t.albums.emptySmartHelp : t.albums.emptyHelp}
    />
  {/key}
  {#if editing}
    {@const present = album}
    <AlbumForm
      album={present} onsaved={(saved) => { album = saved; editing = false; }} ondeleted={() => leave(present)} onclose={() => (editing = false)}
    />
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

  main p {
    color: var(--quiet);
  }

  @media (max-width: 700px) {
    .words {
      display: none;
    }
  }
</style>
