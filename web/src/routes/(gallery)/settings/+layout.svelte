<script lang="ts">
  import '#lib/settings/settings.css';
  import { page } from '$app/state';
  import Bar from '#lib/frame/Bar.svelte';
  import { session } from '#lib/session.svelte.ts';
  import { settingsPages } from '#lib/settings/pages.ts';
  import { t } from '#lib/text/index.ts';
  import Icon from '#lib/ui/Icon.svelte';

  let { children } = $props();

  const pages = $derived(session.current && session.config ? settingsPages(session.current, session.config) : []);
  const [name = '', within] = $derived(page.url.pathname.split('/').slice(2));
  const open = $derived(pages.find((entry) => entry.name === name));
</script>

<Bar title={open?.title ?? t.settings.title}>
  {#snippet before()}
    {#if name}<a class="back" href={within && open ? `/settings/${name}` : '/settings'} aria-label={(within && open?.title) || t.settings.back}><Icon name="back" /></a>{/if}
  {/snippet}
</Bar>

<div class={['settings', { chosen: name }]}>
  <nav aria-label={t.settings.title}>
    {#each pages as entry (entry.name)}
      <a href="/settings/{entry.name}" class={{ first: entry.first }} aria-current={entry === open ? 'page' : undefined}>
        {entry.title}<Icon name="right" />
      </a>
    {/each}
  </nav>
  <main>
    {#if open}{@render children()}{:else if name}<p>{t.settings.notAvailable}</p>{:else}{@render children()}{/if}
  </main>
</div>

<style>
  .settings {
    display: grid;
    grid-template-columns: 220px minmax(0, 720px);
    padding: 12px 24px 80px 8px;
    gap: clamp(24px, 5vw, 72px);
  }

  nav {
    position: sticky;
    top: calc(var(--bar) + 12px);
    display: grid;
    align-self: start;
    gap: 2px;
  }

  nav a {
    display: flex;
    align-items: center;
    justify-content: space-between;
    min-height: 44px;
    padding: 0 12px;
    border-radius: 8px;
    text-decoration: none;
  }

  nav a:hover {
    background: var(--panel);
  }

  nav a[aria-current] {
    color: var(--thistle);
    background: var(--thistle-soft);
    font-weight: 600;
  }

  .first {
    margin-top: 18px;
  }

  nav :global(svg),
  .back {
    display: none;
  }

  @media (max-width: 900px) {
    /* Either the list or one of its pages. */
    .settings {
      grid-template-columns: minmax(0, 720px);
      padding: 8px 16px 40px;
    }

    .chosen nav,
    .settings:not(.chosen) main {
      display: none;
    }

    nav {
      position: static;
      align-self: stretch;
    }

    nav a {
      min-height: 54px;
      padding: 0 4px;
      border-radius: 0;
      border-bottom: 1px solid var(--line);
    }

    nav :global(svg) {
      display: block;
      width: 18px;
      color: var(--quiet);
    }

    .back {
      display: grid;
      width: 44px;
      height: 44px;
      margin-left: -8px;
      place-items: center;
    }
  }
</style>
