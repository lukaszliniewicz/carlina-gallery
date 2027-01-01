<!-- All folders in the sidebar. What is in one is only asked for when somebody opens it. Photos can be let go above them. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { SvelteMap, SvelteSet } from 'svelte/reactivity';
  import { page } from '$app/state';
  import { APIError } from '../auth';
  import { keepTrying } from '../keep-trying';
  import { carried, takesPhotos } from '../photos/carried.svelte';
  import { locale, t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import { message } from '../ui/message.svelte';
  import { folderOf, sourceFolders, type SourceFolder, type Subfolder } from './api';
  import { folders } from './doing.svelte';

  let tops = $state.raw<SourceFolder[]>();
  const inside = new SvelteMap<string, Subfolder[]>();
  const opened = new SvelteSet<string>();
  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Nothing on the page looks at it.
  const asked = new Map<string, AbortController>();

  const here = $derived(page.url.pathname.split('/')[2]);
  /** The chosen folder in which the open one lies. Photos stay within it. */
  const source = $derived(folders.here && (folders.here.path[0]?.id ?? folders.here.id));

  $effect(() => {
    void folders.changes;
    return keepTrying(sourceFolders, (found) => {
      if (tops) void refresh(found);
      else if (found.length === 1) open(found[0].id);
      tops = found;
    }, () => {});
  });

  /** Where the open folder was, because it can also move */
  let last: string | undefined;
  $effect(() => {
    const folder = folders.here;
    if (!folder) return;
    untrack(() => {
      inside.set(folder.id, folder.folders);
      // Somebody may close it again afterwards.
      const place = [...folder.path, folder].map(({ id }) => id).join('/');
      if (place === last) return;
      last = place;
      for (const { id } of folder.path) open(id);
      if (folder.folders.length) opened.add(folder.id);
    });
  });

  $effect(() => () => {
    for (const request of asked.values()) request.abort();
  });

  /** From the top, because a folder that was open may be in the trash by now, or in another place. */
  const refresh = (list: Subfolder[]): Promise<unknown> =>
    Promise.all(list.filter(({ id, has_folders }) => has_folders && opened.has(id)).map(({ id }) => renew(id)));
  const renew = async (id: string): Promise<unknown> => refresh((await load(id)) ?? []);

  async function load(id: string) {
    asked.get(id)?.abort();
    const request = new AbortController();
    asked.set(id, request);
    try {
      const { folders: found } = await folderOf(id, request.signal);
      if (request.signal.aborted) return;
      inside.set(id, found);
      return found;
    } catch (error) {
      if (request.signal.aborted) return;
      const gone = error instanceof APIError && error.status === 404;
      if (!gone && inside.has(id)) return; // What was in it before says more than nothing.
      opened.delete(id);
      inside.delete(id);
      if (!gone) message.say(t.common.loadProblem);
    }
  }

  function open(id: string) {
    if (opened.has(id)) return;
    opened.add(id);
    void renew(id); // Something may have changed while it was closed.
  }

  const toggle = (id: string) => (opened.has(id) ? opened.delete(id) : open(id));
</script>

{#snippet branch({ id, name, photos, has_folders: more }: Subfolder, above: string[], top: SourceFolder)}
  {@const possible = top.id === source && !!top.may_receive && id !== here}
  <li>
    <div
      class={['row', { out: carried.count && !possible }]} style:--depth={above.length}
      {@attach takesPhotos(possible ? { id, name, above } : undefined, more ? () => open(id) : undefined)}
    >
      {#if more}
        <button type="button" aria-expanded={opened.has(id)} aria-label={t.folderChoice.below(name)} onclick={() => toggle(id)}><Icon name="right" /></button>
      {:else}<span class="end"></span>{/if}
      <a href="/folders/{id}" title={name} aria-current={id === here ? 'page' : undefined}><b>{name}</b><small aria-label={t.photos.count(photos)}>{photos.toLocaleString(locale)}</small></a>
    </div>
    {#if more && opened.has(id)}
      <ul aria-label={t.folderChoice.below(name)}>
        {#each inside.get(id) ?? [] as folder (folder.id)}{@render branch(folder, [...above, id], top)}{/each}
      </ul>
    {/if}
  </li>
{/snippet}

<nav aria-label={t.pages.folders}>
  <ul>
    {#each tops ?? [] as top (top.id)}{@render branch(top, [], top)}{/each}
  </ul>
</nav>
{#if carried.count}<p class="note">{t.folders.carry}</p>{/if}

<style>
  nav {
    flex: 1;
  }

  ul {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .row {
    display: flex;
    align-items: center;
    padding-left: calc(min(var(--depth), 8) * 14px);
    border-radius: 8px;
  }

  .row:hover {
    background: var(--panel);
  }

  .row:has([aria-current]) {
    color: var(--thistle);
    background: var(--thistle-soft);
  }

  .out {
    opacity: 0.45;
  }

  .row:global(.over) {
    outline: 2px solid var(--thistle);
    outline-offset: -2px;
    background: var(--thistle-soft);
  }

  button,
  .end {
    display: grid;
    flex: none;
    width: 28px;
    height: 40px;
    place-items: center;
    color: var(--quiet);
  }

  button :global(svg) {
    width: 16px;
    transition: rotate 0.15s;
  }

  [aria-expanded='true'] :global(svg) {
    rotate: 90deg;
  }

  a {
    display: flex;
    flex: 1;
    align-items: center;
    min-height: 40px;
    padding-right: 10px;
    gap: 10px;
    text-decoration: none;
  }

  b {
    flex: 1;
    overflow: hidden;
    font-weight: 400;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  [aria-current] b {
    font-weight: 600;
  }

  small {
    color: var(--quiet);
    font-size: 14px;
    font-variant-numeric: tabular-nums;
  }

  .note {
    position: sticky;
    bottom: 0;
    padding: 12px;
    border-radius: 8px;
    background: var(--panel);
    font-size: 15px;
  }

  /* A finger needs more room. */
  @media (hover: none) {
    button,
    .end {
      width: 40px;
      height: 44px;
    }

    a {
      min-height: 44px;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    button :global(svg) {
      transition: none;
    }
  }
</style>
