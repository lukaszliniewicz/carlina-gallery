<script lang="ts">
  import { goto } from '$app/navigation';
  import { albums, createAlbum, deleteAlbum, type Album } from '../albums/api';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import Icon from '../ui/Icon.svelte';
  import Picture from '../ui/Picture.svelte';
  import { act } from './actions';
  import type { Asked } from './Asking.svelte';

  let { list, target, count, photos, onclose }: Asked = $props();

  let known = $state.raw<Album[]>();
  let text = $state('');
  let shared = $state(false);
  let busy = $state(false);
  let problem = $state(false);

  const name = $derived(text.trim());
  const alike = (one: string, other: string) => one.localeCompare(other, undefined, { sensitivity: 'base' }) === 0;
  const shown = $derived((known ?? []).filter((album) => album.may.change && !album.smart
    && album.name.toLocaleLowerCase().includes(name.toLocaleLowerCase())));
  const isNew = $derived(name && known && !known.some((album) => alike(album.name, name)));
  const memberships = $derived(session.current?.memberships ?? []);
  const library = $derived(memberships.find(({ library_id }) => library_id === photos[0]?.library) ?? memberships[0]);

  $effect(() => {
    const under = new AbortController();
    albums(under.signal).then((found) => (known = found), () => (problem = !under.signal.aborted));
    return () => under.abort();
  });

  async function add(album: Album, back?: () => void) {
    const open = { label: t.common.open, run: () => void goto(`/albums/${album.id}`) };
    // The target can be of a class, so a copy would not have its methods.
    const those = { which: () => target.which(), has: (id: string) => target.has(id), back };
    if (await act(list, those, [{ add_to_album: album.id }], (number) => t.done.album(number, album.name), open)) onclose(true);
  }

  async function run(work: () => Promise<void>) {
    if (busy) return;
    busy = true;
    problem = false;
    try {
      await work();
    } catch {
      problem = true;
    }
    busy = false;
  }

  const create = () => run(async () => {
    const album = await createAlbum({ name, library: library.library_id, private: !shared });
    // If the photos do not get into it, a second try must not make another one.
    known = [album, ...(known ?? [])];
    await add(album, () => void deleteAlbum(album.id).catch(() => {}));
  });

  function enter(event: SubmitEvent) {
    event.preventDefault();
    if (isNew) void create();
    else if (shown.length === 1) void run(() => add(shown[0]));
  }
</script>

<Dialog title={t.albumDialog.title(t.photos.count(count))} onclose={() => onclose(false)}>
  <form class="field" onsubmit={enter}>
    <label for="album">{t.albumDialog.name}</label>
    <input id="album" bind:value={text} maxlength="160" autocomplete="off" />
  </form>
  {#if problem}<p class="form-message error" role="alert">{known ? t.common.saveProblem : t.common.loadProblem}</p>{/if}
  {#if isNew && library}
    <div class="new">
      {#if library.role !== 'viewer'}
        <label class="choice"><input type="checkbox" bind:checked={shared} /><span>{t.albumDialog.shared(library.library_name)}</span></label>
      {/if}
      <button class="primary-action" type="button" disabled={busy} onclick={create}>{t.albumDialog.create(name)}</button>
    </div>
  {/if}
  {#if known && !known.length && !name}<p class="quiet">{t.albumDialog.none}</p>{/if}
  <ul>
    {#each shown as album (album.id)}
      <li>
        <button type="button" disabled={busy} onclick={() => run(() => add(album))}>
          <span class="cover">{#if album.cover.length}<Picture photo={album.cover[0]} width={56} alt="" />{:else}<Icon name="album" />{/if}</span>
          <span><b>{album.name}</b><small>{t.photos.count(album.photos)}</small></span>
        </button>
      </li>
    {/each}
  </ul>
</Dialog>

<style>
  .form-message,
  .new,
  .quiet {
    margin-top: 14px;
  }

  .new {
    display: grid;
    gap: 14px;
    justify-items: start;
  }

  .quiet {
    color: var(--quiet);
  }

  ul {
    margin: 14px -8px 0;
    padding: 0;
    list-style: none;
  }

  li button {
    display: grid;
    grid-template-columns: 56px 1fr;
    align-items: center;
    width: 100%;
    padding: 8px;
    gap: 14px;
    border-radius: 8px;
    text-align: start;
  }

  li button:hover {
    background: var(--panel);
  }

  .cover {
    display: grid;
    width: 56px;
    height: 56px;
    overflow: hidden;
    border-radius: 6px;
    color: var(--quiet);
    background: var(--panel);
    place-items: center;
  }

  b,
  small {
    display: block;
  }

  b {
    overflow-wrap: anywhere;
  }

  small {
    color: var(--quiet);
  }
</style>
