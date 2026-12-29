<!-- The folders that photos come from. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import Bar from '../frame/Bar.svelte';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import { sourceFolders, type SourceFolder } from './api';
  import FolderList from './FolderList.svelte';

  let known = $state.raw<SourceFolder[]>();
  let problem = $state(false);

  $effect(() => {
    const under = new AbortController();
    sourceFolders(under.signal).then((found) => {
      // Nobody has to choose from a list of one.
      if (found.length === 1) void goto(`/folders/${found[0].id}`, { replace: true });
      else known = found;
    }, () => (problem = !under.signal.aborted));
    return () => under.abort();
  });

  // Several people often have a folder of the same name.
  const libraryOf = (id: string) => session.current?.memberships.find(({ library_id }) => library_id === id)?.library_name;
  const folders = $derived(known?.map((folder) => ({
    ...folder, note: [libraryOf(folder.library), t.folders.kinds[folder.kind]].filter(Boolean).join(', ')
  })) ?? []);
</script>

<Bar title={t.pages.folders} search />
<main>
  {#if problem}<p class="form-message error" role="alert">{t.common.loadProblem}</p>{/if}
  {#if known && !known.length}
    <div class="none">
      <h2>{t.folders.none}</h2>
      <p>{t.folders.noneHelp}</p>
      {#if session.mayAddFolders()}<a class="primary-action" href="/settings/folders">{t.photos.addFolder}</a>{/if}
    </div>
  {/if}
  <FolderList {folders} />
</main>

<style>
  main {
    padding: 8px 24px 100px 8px;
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

  .none a {
    justify-self: start;
  }

  @media (max-width: 700px) {
    main {
      padding: 8px 12px 90px;
    }
  }
</style>
