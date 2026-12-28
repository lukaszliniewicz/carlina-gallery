<!-- What is in one folder: other folders first, and then its photos. -->
<script lang="ts">
  import Back from '../frame/Back.svelte';
  import Bar from '../frame/Bar.svelte';
  import { keepTrying } from '../keep-trying';
  import Photos from '../photos/Photos.svelte';
  import { questionIn } from '../photos/question';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import Toast from '../ui/Toast.svelte';
  import { session } from '../session.svelte';
  import { destinations, type Destination } from '../uploads/api';
  import UploadButton from '../uploads/UploadButton.svelte';
  import { allIn, folderOf, sourceFolders, type Folder } from './api';
  import FolderList from './FolderList.svelte';
  import LeaveThisOut from './LeaveThisOut.svelte';

  let { id }: { id: string } = $props();

  let folder = $state.raw<Folder>();
  let failed = $state<'gone' | 'problem'>();
  /** The chosen folder that this one belongs to, if the person can upload into it. */
  let destination = $state.raw<Destination>();
  /** Whether there is anything above the folder of a source. */
  let several = $state(false);
  let leaving = $state(false);

  $effect(() => keepTrying((signal) => folderOf(id, signal), (found) => (folder = found), (why) => (failed = why)));
  $effect(() => {
    if (!folder) return;
    const source = folder.path[0]?.id ?? folder.id;
    const under = new AbortController();
    if (session.config?.browser_upload_enabled) {
      destinations(under.signal).then((found) => (destination = found.destinations.find(({ folder }) => folder === source)), () => {});
    }
    if (!folder.path.length) sourceFolders(under.signal).then((found) => (several = found.length > 1), () => {});
    return () => under.abort();
  });

  const within = $derived(`?inside=${id}`);
  const all = $derived(folder ? allIn(folder) : 0);
  const above = $derived(folder?.path.at(-1));
</script>

{#snippet back()}
  {#if above}<Back href="/folders/{above.id}" label={t.folders.backTo(above.name)} />
  {:else if several || failed}<Back href="/folders" label={t.folders.back} />{/if}
{/snippet}
{#snippet end()}
  {#if folder?.source && folder.path.length && session.config?.source_management_enabled}
    <button class="quiet-action" type="button" aria-label={t.folders.leaveOut} title={t.folders.leaveOut} onclick={() => (leaving = true)}><Icon name="remove" /></button>
  {/if}
  {#if folder && destination}<UploadButton destination={{ ...destination, folder: folder.id, name: folder.name }} />{/if}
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
        <a class="all" href="/?folder={id}">{t.folders.all(all)}</a>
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
  {#if failed === 'gone'}<main class="gone"><h2>{t.folders.gone}</h2><p>{t.folders.goneHelp}</p></main><Toast />
  {:else if failed}<main class="gone"><p role="alert">{t.common.tryingAgain}</p></main>{/if}
{/if}
{#if leaving && folder?.source}<LeaveThisOut {folder} source={folder.source} onclose={() => (leaving = false)} />{/if}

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
