<!-- The bar above every page: its title, what belongs to the page, and the person's own menu. -->
<script lang="ts">
  import type { Snippet } from 'svelte';
  import { t } from '../text';
  import AccountMenu from './AccountMenu.svelte';

  let { title, before, children }: {
    title: string;
    /** In front of the title, such as the way back. */
    before?: Snippet;
    children?: Snippet;
  } = $props();
</script>

<svelte:head><title>{title}, {t.gallery}</title></svelte:head>

<header>
  {@render before?.()}
  <h1>{title}</h1>
  <div class="end">{@render children?.()}<AccountMenu /></div>
</header>

<style>
  header {
    position: sticky;
    top: 0;
    z-index: 4;
    display: flex;
    align-items: center;
    height: var(--bar);
    padding: 0 16px 0 8px;
    gap: 14px;
    background: var(--ground);
  }

  h1 {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .end {
    display: flex;
    align-items: center;
    margin-left: auto;
    gap: 6px;
  }

  @media (max-width: 700px) {
    header {
      padding: 0 6px 0 12px;
      gap: 6px;
    }

    h1 {
      font-size: 23px;
    }
  }
</style>
