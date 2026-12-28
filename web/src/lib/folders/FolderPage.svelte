<!-- What is in one folder: other folders first, and then its photos. -->
<script lang="ts">
  import Back from '../frame/Back.svelte';
  import Bar from '../frame/Bar.svelte';
  import Photos from '../photos/Photos.svelte';
  import { questionIn } from '../photos/question';
  import { t } from '../text';
  import Toast from '../ui/Toast.svelte';
  import { session } from '../session.svelte';
  import { destinations } from '../uploads/api';
  import UploadButton from '../uploads/UploadButton.svelte';
  import { folderOf, sourceFolders, type Folder } from './api';
  import FolderList from './FolderList.svelte';

  let { id }: { id: string } = $props();

  let folder = $state.raw<Folder>();
  let gone = $state(false);
  /** Somebody can upload to the folders of their own Nextcloud account. */
  let own = $state(false);
  /** Whether there is anything above the folder of a source. */
  let several = $state(false);

  $effect(() => {
    const under = new AbortController();
    folderOf(id, under.signal).then(async (found) => {
      folder = found;
      const source = found.path[0]?.id ?? found.id;
      own = session.config?.browser_upload_enabled === true && (await destinations(under.signal)).destinations.some(({ folder }) => folder === source);
      if (!found.path.length) several = (await sourceFolders(under.signal)).length > 1;
    }).catch(() => (gone = !under.signal.aborted && !folder));
    return () => under.abort();
  });

  const within = $derived(`?inside=${id}`);
  const all = $derived((folder?.photos ?? 0) + (folder?.folders.reduce((sum, { photos }) => sum + photos, 0) ?? 0));
  const above = $derived(folder?.path.at(-1));
</script>

{#snippet back()}
  {#if above}<Back href="/folders/{above.id}" label={t.folders.backTo(above.name)} />
  {:else if several || gone}<Back href="/folders" label={t.folders.back} />{/if}
{/snippet}
{#snippet end()}
  {#if folder && own}<UploadButton destination={{ library: folder.library, folder: folder.id, name: folder.name }} />{/if}
{/snippet}
{#snippet inside()}
  {#if folder && (folder.path.length > 1 || folder.folders.length)}
    <div class="inside">
      {#if folder.path.length > 1}
        <nav aria-label={t.folders.path}>
          {#each folder.path as { id, name } (id)}<a href="/folders/{id}">{name}</a><span aria-hidden="true">/</span>{/each}{folder.name}
        </nav>
      {/if}
      {#if folder.folders.length}
        <FolderList folders={folder.folders} />
        <a class="all" href="/photos?folder={id}">{t.folders.all(all)}</a>
      {/if}
    </div>
  {/if}
{/snippet}

{#if folder?.photos}
  <Photos question={questionIn(within)} {within} title={folder.name} above={inside} before={back} {end} />
{:else if folder}
  <Bar title={folder.name} before={back} children={end} />
  <main>{@render inside()}</main>
  <Toast />
{:else}
  <Bar title={t.pages.folders} before={back} />
  {#if gone}<main class="gone"><h2>{t.folders.gone}</h2><p>{t.folders.goneHelp}</p></main>{/if}
{/if}

<style>
  .inside {
    display: grid;
    padding: 8px 8px 26px;
    gap: 16px;
  }

  nav {
    color: var(--quiet);
    overflow-wrap: anywhere;
  }

  nav a {
    text-underline-offset: 3px;
  }

  nav span {
    margin: 0 7px;
  }

  .all {
    justify-self: start;
    padding: 10px 0;
    font-weight: 600;
    text-underline-offset: 3px;
  }

  .gone {
    display: grid;
    max-width: 46ch;
    padding: 14vh 12px 0;
    gap: 12px;
  }

  .gone p {
    color: var(--quiet);
  }

  @media (min-width: 701px) {
    .inside {
      padding-right: 72px;
    }
  }

  @media (max-width: 700px) {
    .inside {
      padding-inline: 12px;
    }
  }
</style>
