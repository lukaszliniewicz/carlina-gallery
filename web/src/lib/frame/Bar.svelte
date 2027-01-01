<!-- The bar above every page: its title, what belongs to the page, and the person's own menu. -->
<script lang="ts">
  import type { Snippet } from 'svelte';
  import Search from '../search/Search.svelte';
  import { t } from '../text';
  import AccountMenu from './AccountMenu.svelte';

  let { title, search = false, before, children }: {
    title: string;
    search?: boolean;
    /** In front of the title, such as the way back. */
    before?: Snippet;
    children?: Snippet;
  } = $props();
</script>

<svelte:head><title>{title}, {t.gallery}</title></svelte:head>

<header>
  {@render before?.()}
  <h1 class={{ steady: search }}>{title}</h1>
  {#if search}<Search />{/if}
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
    padding: 0 16px 0 var(--start);
    gap: 14px;
    background: var(--ground);
  }

  h1 {
    flex: none;
    max-width: 60%;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* The search stays where it is while the month in the title changes. */
  .steady {
    min-width: 232px;
  }

  .end {
    display: flex;
    flex: none;
    align-items: center;
    margin-left: auto;
    gap: 6px;
  }

  @media (max-width: 700px) {
    header {
      padding: 0 6px 0 12px;
      gap: 6px;
    }

    h1,
    .steady {
      flex: 0 1 auto;
      min-width: 0;
      max-width: none;
      font-size: 23px;
    }

    .steady ~ .end {
      margin-left: 0;
    }
  }
</style>
