<!-- The settings that somebody can open: in the sidebar, and on a phone as a page of its own. -->
<script lang="ts">
  import { page } from '$app/state';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import { settingsPages } from './pages';

  const pages = $derived(session.current && session.config ? settingsPages(session.current, session.config) : []);
  const name = $derived(page.url.pathname.split('/')[2]);
</script>

<nav aria-label={t.settings.title}>
  {#each pages as entry (entry.name)}
    <a href="/settings/{entry.name}" class={{ first: entry.first }} aria-current={entry.name === name ? 'page' : undefined}>
      {entry.title}<Icon name="right" />
    </a>
  {/each}
</nav>

<style>
  nav {
    display: grid;
    gap: 2px;
  }

  a {
    display: flex;
    align-items: center;
    justify-content: space-between;
    min-height: 44px;
    padding: 0 12px;
    border-radius: 8px;
    text-decoration: none;
  }

  a:hover {
    background: var(--panel);
  }

  a[aria-current] {
    color: var(--thistle);
    background: var(--thistle-soft);
    font-weight: 600;
  }

  .first {
    margin-top: 18px;
  }

  a :global(svg) {
    display: none;
  }

  @media (max-width: 700px) {
    a {
      min-height: 54px;
      padding: 0 4px;
      border-radius: 0;
      border-bottom: 1px solid var(--line);
    }

    a :global(svg) {
      display: block;
      width: 18px;
      color: var(--quiet);
    }
  }
</style>
