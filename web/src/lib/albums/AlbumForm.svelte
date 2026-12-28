<!-- A new album, or the settings of one. -->
<script lang="ts">
  import { APIError } from '../auth';
  import type { Selection } from '../photos/api';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { changeAlbum, createAlbum, deleteAlbum, type Album } from './api';

  let { album, selection, near, onsaved, ondeleted, onclose }: {
    album?: Album;
    /** For a new album that fills itself. */
    selection?: Selection;
    /** The library in which a new one is most useful */
    near?: string;
    onsaved: (album: Album) => void;
    ondeleted?: () => void;
    onclose: () => void;
  } = $props();

  // Other people have other favourites and stars, so an album of these cannot be the same for everyone.
  const personal = $derived(/"favourite":"mine"|"rating":/.test(JSON.stringify(selection ?? {})));
  const memberships = $derived(session.current?.memberships ?? []);
  let library = $derived(album?.library ?? near ?? memberships[0]?.library_id);
  const chosen = $derived(memberships.find(({ library_id }) => library_id === library));
  let name = $derived(album?.name ?? '');
  let description = $derived(album?.description ?? '');
  let order = $derived(album?.order ?? 'date');
  let shared = $derived(album ? !album.private : false);
  let sure = $state(false);
  let busy = $state(false);
  let problem = $state('');

  async function run(work: () => Promise<void>) {
    if (busy) return;
    busy = true;
    problem = '';
    await work().catch((error: unknown) => {
      problem = error instanceof APIError && error.code === 'album_needed' ? t.albumDialog.needed : t.common.saveProblem;
    });
    busy = false;
  }

  function save(event: SubmitEvent) {
    event.preventDefault();
    void run(async () => {
      const common = { name: name.trim(), private: !shared };
      onsaved(await (album ? changeAlbum(album.id, { ...common, description: description.trim(), order }) : createAlbum({ ...common, library, selection })));
    });
  }

  const remove = (gone: Album) => run(async () => {
    await deleteAlbum(gone.id);
    ondeleted?.();
  });
</script>

<Dialog title={album ? t.albums.edit : t.albums.create} {onclose}>
  <form onsubmit={save}>
    {#if selection}<p>{t.albums.fills}</p>{/if}
    <div class="field"><label for="name">{t.albums.name}</label><input id="name" required maxlength="160" autocomplete="off" bind:value={name} /></div>
    {#if album}
      <div class="field"><label for="description">{t.albums.description}</label><textarea id="description" rows="2" maxlength="2000" bind:value={description}></textarea></div>
      {#if !album.smart}
        <fieldset>
          <legend>{t.albums.order}</legend>
          <label class="choice"><input type="radio" value="date" bind:group={order} /><span>{t.albums.byDate}</span></label>
          <label class="choice"><input type="radio" value="hand" bind:group={order} /><span>{t.albums.byHand}<small>{t.albums.byHandHelp}</small></span></label>
        </fieldset>
      {/if}
    {:else if memberships.length > 1}
      <div class="field">
        <label for="library">{t.settings.library}</label>
        <select id="library" bind:value={library}>{#each memberships as { library_id, library_name } (library_id)}<option value={library_id}>{library_name}</option>{/each}</select>
      </div>
    {/if}
    {#if chosen && chosen.role !== 'viewer' && !personal && (!album || album.private || album.may.hide)}
      <label class="choice"><input type="checkbox" bind:checked={shared} /><span>{t.albumDialog.shared(chosen.library_name)}</span></label>
    {/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    <div class="actions">
      <button class="primary-action" disabled={busy || !name.trim()}>{album ? t.common.save : t.albumDialog.create(name.trim() || t.albums.create)}</button>
      <button class="secondary-action" type="button" onclick={onclose}>{t.common.cancel}</button>
    </div>
  </form>
  {#if album && ondeleted}
    <div class="delete">
      <p>{t.albums.deleteHelp}</p>
      {#if sure}<button class="danger-action" type="button" disabled={busy} onclick={() => remove(album)}>{t.albums.reallyDelete}</button>
      {:else}<button class="danger-action" type="button" onclick={() => (sure = true)}>{t.albums.delete}</button>{/if}
    </div>
  {/if}
</Dialog>

<style>
  form,
  fieldset,
  .delete {
    display: grid;
    gap: 16px;
  }

  fieldset {
    gap: 12px;
  }

  textarea {
    resize: vertical;
  }

  .delete {
    margin-top: 24px;
    padding-top: 18px;
    border-top: 1px solid var(--line);
    justify-items: start;
  }

  .delete p {
    color: var(--quiet);
  }
</style>
