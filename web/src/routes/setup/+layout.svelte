<!-- The way through a new gallery, with a page for each step. Without a sidebar, because there is nothing to see yet. -->
<script lang="ts">
  import '#lib/settings/settings.css';
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { session } from '#lib/session.svelte.ts';
  import { t } from '#lib/text/index.ts';
  import Icon from '#lib/ui/Icon.svelte';
  import Thistle from '#lib/ui/Thistle.svelte';
  import UploadPanel from '#lib/uploads/UploadPanel.svelte';

  let { children } = $props();

  // Whoever does not run the gallery only says where their photos are.
  const steps = $derived(session.current?.user.system_role === 'admin' ? (['photos', 'previews', 'more'] as const) : (['photos'] as const));
  const addresses = { photos: '/setup', previews: '/setup/previews', more: '/setup/more' };
  const at = $derived(Math.max(0, steps.findIndex((step) => addresses[step] === page.url.pathname)));
  const { title, help } = $derived(t.setup[steps[at]]);

  // The other steps would be empty for them.
  const closed = $derived(steps.length === 1 && [addresses.previews, addresses.more].includes(page.url.pathname));
  $effect(() => {
    if (session.current && closed) void goto(addresses.photos, { replaceState: true });
  });
</script>

<svelte:head><title>{title}</title></svelte:head>

<div class="setup">
  <header>
    <Thistle />
    {#if steps.length > 1}
      <nav aria-label={t.setup.title}>
        <ol>
          {#each steps as step, index (step)}
            <li>
              <a href={addresses[step]} aria-current={index === at ? 'step' : undefined}>
                <span aria-hidden="true">{#if index < at}<Icon name="tick" />{:else}{index + 1}{/if}</span>{t.setup.steps[step]}
              </a>
            </li>
          {/each}
        </ol>
      </nav>
    {/if}
    <a class="later" href="/">{t.setup.later}</a>
  </header>
  <main>
    <h1>{title}</h1>
    <p>{help}</p>
    {@render children()}
  </main>
  <div class="large" aria-hidden="true"><Thistle /></div>
</div>
<UploadPanel />

<style>
  .setup {
    display: grid;
    grid-template-columns: 220px minmax(0, 640px);
    min-height: 100dvh;
    padding: 48px max(24px, 7vw) 96px;
    gap: clamp(32px, 6vw, 96px);
  }

  header {
    position: sticky;
    top: 48px;
    display: grid;
    align-self: start;
    gap: 28px;
    justify-items: start;
  }

  header > :global(svg) {
    width: 48px;
    height: 48px;
  }

  nav {
    width: 100%;
  }

  ol {
    display: grid;
    margin: 0;
    padding: 0;
    gap: 4px;
    list-style: none;
  }

  li a {
    display: flex;
    align-items: center;
    min-height: 44px;
    gap: 12px;
    color: var(--quiet);
    text-decoration: none;
  }

  li a:hover {
    color: var(--ink);
  }

  li span {
    display: grid;
    width: 28px;
    height: 28px;
    flex: none;
    place-items: center;
    border-radius: 50%;
    font-size: 15px;
    box-shadow: inset 0 0 0 1px var(--edge);
  }

  li span :global(svg) {
    width: 16px;
  }

  [aria-current] {
    color: var(--ink);
    font-weight: 600;
  }

  [aria-current] span {
    color: var(--on-thistle);
    background: var(--thistle);
    box-shadow: none;
  }

  .later {
    color: var(--quiet);
  }

  main {
    display: grid;
    align-content: start;
    gap: 24px;
  }

  h1 {
    font-size: 34px;
  }

  h1 + p {
    max-width: 60ch;
    margin-top: -10px;
  }

  /* The same thistle as on the pages before, where there is room for it beside the steps. */
  .large {
    position: fixed;
    z-index: -1;
    bottom: -34vmin;
    left: calc(max(24px, 7vw) + 220px + clamp(32px, 6vw, 96px) + 640px + 1vmin);
  }

  .large > :global(svg) {
    width: 96vmin;
    height: 96vmin;
    color: var(--thistle-soft);
  }

  @media (max-width: 1200px) {
    .large {
      display: none;
    }
  }

  @media (max-width: 900px) {
    .setup {
      grid-template-columns: minmax(0, 640px);
      align-content: start;
      padding: 20px 20px 96px;
      gap: 28px;
    }

    header {
      position: static;
      grid-template-columns: auto minmax(0, 1fr) auto;
      width: 100%;
      align-items: center;
      gap: 16px;
    }

    header > :global(svg) {
      width: 36px;
      height: 36px;
    }

    .later {
      grid-column: -2;
    }

    ol {
      display: flex;
      gap: 10px;
    }

    /* The names have no room beside the numbers. The title says where somebody is. */
    li a {
      width: 28px;
      overflow: hidden;
      white-space: nowrap;
    }
  }
</style>
