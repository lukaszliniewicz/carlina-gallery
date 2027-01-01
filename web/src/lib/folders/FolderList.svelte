<script lang="ts">
  import { takesPhotos } from '../photos/carried.svelte';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import type { Subfolder } from './api';

  let { folders, above }: {
    /** With a note, where the name alone does not say which folder it is. */
    folders: (Subfolder & { note?: string })[];
    /** The folders in which these lie, if somebody can drag photos into them. */
    above?: string[];
  } = $props();
</script>

<ul>
  {#each folders as { id, name, photos, note } (id)}
    <li>
      <a href="/folders/{id}" {@attach takesPhotos(above && { id, name, above })}>
        <Icon name="folder" />
        <span><b>{name}</b>{#if note}<small>{note}</small>{/if}<small>{t.photos.count(photos)}</small></span>
      </a>
    </li>
  {/each}
</ul>

<style>
  ul {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(250px, 1fr));
    margin: 0;
    padding: 0;
    gap: 10px;
    list-style: none;
  }

  a {
    display: flex;
    align-items: center;
    height: 100%;
    min-height: 66px;
    padding: 10px 16px;
    gap: 14px;
    border-radius: 8px;
    background: var(--panel);
    text-decoration: none;
  }

  a:hover {
    background: var(--press);
  }

  a:global(.over) {
    outline: 2px solid var(--thistle);
    background: var(--thistle-soft);
  }

  a :global(svg) {
    flex: none;
  }

  span {
    min-width: 0;
  }

  b,
  small {
    display: block;
    overflow-wrap: anywhere;
  }

  b {
    font-weight: 600;
  }

  small {
    color: var(--quiet);
  }
</style>
