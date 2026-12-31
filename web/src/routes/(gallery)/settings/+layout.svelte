<script lang="ts">
  import '#lib/settings/settings.css';
  import { page } from '$app/state';
  import Bar from '#lib/frame/Bar.svelte';
  import { session } from '#lib/session.svelte.ts';
  import { settingsPages } from '#lib/settings/pages.ts';
  import SettingsList from '#lib/settings/SettingsList.svelte';
  import { t } from '#lib/text/index.ts';
  import Icon from '#lib/ui/Icon.svelte';

  let { children } = $props();

  const pages = $derived(session.current && session.config ? settingsPages(session.current, session.config) : []);
  const [name = '', within] = $derived(page.url.pathname.split('/').slice(2));
  const open = $derived(pages.find((entry) => entry.name === name));
</script>

<Bar title={open?.title ?? t.settings.title}>
  {#snippet before()}
    {#if name}<a class={['back', { within }]} href={within && open ? `/settings/${name}` : '/settings'} aria-label={(within && open?.title) || t.settings.back}><Icon name="back" /></a>{/if}
  {/snippet}
</Bar>

<main>
  {#if open}{@render children()}{:else if name}<p>{t.settings.notAvailable}</p>{:else}
    <div class="list"><SettingsList /></div>
    {@render children()}
  {/if}
</main>

<style>
  main {
    max-width: 784px;
    padding: 12px var(--start) 80px;
  }

  .list,
  .back {
    display: none;
  }

  .within {
    display: grid;
  }

  .back {
    width: 44px;
    height: 44px;
    margin-left: -8px;
    place-items: center;
  }

  @media (max-width: 700px) {
    main {
      padding: 8px 16px 40px;
    }

    .list,
    .back {
      display: grid;
    }
  }
</style>
