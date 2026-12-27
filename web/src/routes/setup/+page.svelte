<script lang="ts">
  import { onMount } from 'svelte';
  import SetupView from '$lib/SetupView.svelte';
  import { setupRouteForLocation } from '$lib/setup-flow';
  import type { AuthenticatedSession } from '$lib/auth';

  let routeChecked = $state(false);
  let routeClean = $state(false);

  onMount(() => {
    function checkRoute() {
      routeClean =
        setupRouteForLocation(window.location.pathname, window.location.search, window.location.hash) === 'setup';
      routeChecked = true;
    }

    checkRoute();
    window.addEventListener('hashchange', checkRoute);
    window.addEventListener('popstate', checkRoute);
    return () => {
      window.removeEventListener('hashchange', checkRoute);
      window.removeEventListener('popstate', checkRoute);
    };
  });

  function authenticated(_session: AuthenticatedSession) {
    window.location.assign('/');
  }
</script>

<svelte:head>
  <title>Set up Carlina Gallery</title>
</svelte:head>

{#if !routeChecked}
  <main class="auth-page" aria-live="polite">
    <div class="auth-loading"><span class="login-mark">✣</span><strong>Opening setup…</strong></div>
  </main>
{:else if routeClean}
  <SetupView onauthenticated={authenticated} />
{:else}
  <main class="auth-page setup-page">
    <section class="login-card setup-card" aria-labelledby="clean-setup-title">
      <div class="login-mark" aria-hidden="true">✣</div>
      <span class="eyebrow">Operator setup</span>
      <h1 id="clean-setup-title">Open the clean setup address</h1>
      <p>For safety, the one-time setup proof belongs in the form—not in this address. Remove the query or fragment and open <strong>/setup</strong> again.</p>
    </section>
  </main>
{/if}
