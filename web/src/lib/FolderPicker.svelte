<!-- A walk through the folders of an account or of the server. The folder that is open is the chosen one. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { APIError } from './auth';
  import { listFolders, type FolderList, type FolderOrigin } from './sources';
  import { t } from './text';
  import Walk from './ui/Walk.svelte';

  let { origin, start = '/', csrfToken, path = $bindable('') }: {
    origin: FolderOrigin;
    /** Where to begin, if there is such a folder. */
    start?: string;
    csrfToken: string;
    /** The chosen folder. Empty while it is not certain that there is one. */
    path?: string;
  } = $props();

  let folders = $state.raw<FolderList['directories']>([]);
  let next = $state('');
  let busy = $state(false);
  let problem = $state('');
  /** The folder has too many others in it for a list. */
  let tooMany = $state(false);
  let asked = $state('');
  let latest = 0;

  const key = $derived(JSON.stringify(origin));
  const way = $derived([
    { key: '/', name: t.picker.all },
    ...path.split('/').filter(Boolean).map((name, index, names) => ({ name, key: `/${names.slice(0, index + 1).join('/')}` }))
  ]);

  $effect(() => {
    void key;
    const first = start;
    untrack(() => {
      path = '';
      folders = [];
      next = '';
      void open(first);
    });
  });

  async function open(wanted: string) {
    const turn = ++latest;
    asked = wanted;
    busy = true;
    problem = '';
    tooMany = false;
    try {
      const list = await listFolders(origin, { path: wanted }, csrfToken);
      if (turn !== latest) return;
      path = list.path;
      folders = list.directories;
      next = list.next_cursor ?? '';
    } catch (error) {
      if (turn !== latest) return;
      const status = error instanceof APIError ? error.status : 0;
      if (wanted !== '/' && wanted === start && !path && status === 404) return void open('/');
      if (status === 413) {
        path = wanted;
        folders = [];
        next = '';
        tooMany = true;
      } else problem = t.picker.problems[status] ?? t.picker.problem;
    } finally {
      if (turn === latest) busy = false;
    }
  }

  async function more() {
    const turn = ++latest;
    busy = true;
    try {
      const list = await listFolders(origin, { cursor: next }, csrfToken);
      if (turn !== latest) return;
      folders = [...folders, ...list.directories];
      next = list.next_cursor ?? '';
    } catch {
      // The place in the list was forgotten in the meantime, so it starts from the top again.
      if (turn === latest) void open(path);
    } finally {
      if (turn === latest) busy = false;
    }
  }
</script>

<Walk
  {way} here={path} folders={folders.map(({ path, name }) => ({ key: path, name }))} {busy} {problem}
  note={tooMany ? t.picker.tooMany : path && folders.length === 0 && !busy ? t.picker.none : undefined}
  onopen={open} onagain={() => open(asked)} onmore={next ? more : undefined}
/>
