<script lang="ts">
  import '@fontsource-variable/atkinson-hyperlegible-next';
  import '@fontsource-variable/familjen-grotesk';
  import '../app.css';
  import { beforeNavigate } from '$app/navigation';
  import { page } from '$app/state';
  import { onMount } from 'svelte';
  import { newest } from '#lib/newest.ts';
  import { session } from '#lib/session.svelte.ts';
  import { t } from '#lib/text/index.ts';
  import FirstLibrary from '#lib/welcome/FirstLibrary.svelte';
  import SetUp from '#lib/welcome/SetUp.svelte';
  import SignIn from '#lib/welcome/SignIn.svelte';
  import Welcome from '#lib/welcome/Welcome.svelte';

  let { children } = $props();

  /** An administrator can always reach the settings, for example to get access to a library. */
  const settings = $derived(session.current?.user.system_role === 'admin' && page.url.pathname.startsWith('/settings'));

  onMount(() => void session.open());
  beforeNavigate((navigation) => newest(navigation));

  $effect(() => {
    if (session.phase !== 'unreachable' && session.phase !== 'closed') return;
    const again = setInterval(() => void session.open(), 5000);
    return () => clearInterval(again);
  });
</script>

{#if session.phase === 'signed in'}
  {#if session.current?.memberships.length || settings}
    {@render children()}
  {:else}
    <FirstLibrary />
  {/if}
{:else if session.phase === 'signed out'}
  <SignIn />
{:else if session.phase === 'setup'}
  <SetUp />
{:else if session.phase === 'closed'}
  <Welcome title={t.welcome.closed}>
    <p>{t.welcome.closedHelp}</p>
    <pre>docker compose restart gallery</pre>
    <p>{t.welcome.closedThen}</p>
  </Welcome>
{:else if session.phase === 'unreachable'}
  <Welcome title={t.welcome.unreachable}>
    <p>{t.welcome.unreachableHelp}</p>
    <div class="actions"><button class="secondary-action" type="button" onclick={() => session.open()}>{t.common.tryAgain}</button></div>
  </Welcome>
{:else}
  <!-- Usually gone at once, so it only shows words after a moment. -->
  <p class="opening" role="status">{t.welcome.opening}</p>
{/if}

<style>
  pre {
    padding: 12px 16px;
    border-radius: 8px;
    background: var(--panel);
    white-space: pre-wrap;
  }

  .opening {
    display: grid;
    min-height: 100dvh;
    place-items: center;
    animation: appear 0.2s 0.8s both;
  }

  @keyframes appear {
    from {
      opacity: 0;
    }
  }
</style>
