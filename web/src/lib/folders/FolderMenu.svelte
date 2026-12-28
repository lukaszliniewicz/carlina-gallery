<!-- What can be done with a folder. The chosen folder of a source keeps its name and its place. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import Menu, { type Entry } from '../ui/Menu.svelte';
  import type { Folder } from './api';
  import LeaveThisOut from './LeaveThisOut.svelte';
  import MoveFolder from './MoveFolder.svelte';
  import NameFolder from './NameFolder.svelte';
  import TrashFolder from './TrashFolder.svelte';

  let { folder }: { folder: Folder } = $props();

  let asking = $state<'new' | 'name' | 'place' | 'trash' | 'out'>();

  const inside = $derived(folder.path.length > 0);
  const leaveOut = $derived(folder.source && inside && session.config?.source_management_enabled);
  const entries = $derived<Entry[]>([
    ...(folder.may_change ? [{ icon: 'plus', title: t.files.newFolder, run: () => (asking = 'new') }] satisfies Entry[] : []),
    ...(folder.may_change && inside ? [
      { icon: 'pencil', title: t.files.rename, run: () => (asking = 'name') },
      { icon: 'folder', title: t.files.move, run: () => (asking = 'place') },
      { icon: 'trash', title: t.actions.trashLong, run: () => (asking = 'trash') }
    ] satisfies Entry[] : []),
    ...(leaveOut ? [{ icon: 'remove', title: t.folders.leaveOut, run: () => (asking = 'out') }] satisfies Entry[] : []),
    { icon: 'restore', title: t.files.history, run: () => void goto('/folders/changes') }
  ]);
  const close = () => (asking = undefined);
</script>

{#if session.config?.manage_files}
  <button class="quiet-action" type="button" aria-label={t.actions.more} title={t.actions.more} popovertarget="folder-menu"><Icon name="more" /></button>
  <Menu id="folder-menu" {entries} />
{:else if leaveOut}
  <button class="quiet-action" type="button" aria-label={t.folders.leaveOut} title={t.folders.leaveOut} onclick={() => (asking = 'out')}><Icon name="remove" /></button>
{/if}
{#if asking === 'new' || asking === 'name'}<NameFolder {folder} renames={asking === 'name'} onclose={close} />
{:else if asking === 'place'}<MoveFolder {folder} onclose={close} />
{:else if asking === 'trash'}<TrashFolder {folder} onclose={close} />
{:else if asking === 'out' && folder.source}<LeaveThisOut {folder} source={folder.source} onclose={close} />{/if}
