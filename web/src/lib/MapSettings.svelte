<script lang="ts">
  import { onMount } from 'svelte';
  import { APIError, type AuthenticatedSession } from './auth';
  import { getMap, OPEN_FREE_MAP_STYLE, saveMap } from './maps';

  let { auth, onsaved }: { auth: AuthenticatedSession; onsaved?: () => void } = $props();

  let choice = $state<'free' | 'own' | 'none'>();
  let address = $state('');
  let loaded = $state(false);
  let saving = $state(false);
  let saved = $state(false);
  let problem = $state('');

  const style = $derived(choice === 'free' ? OPEN_FREE_MAP_STYLE : choice === 'own' ? address.trim() : '');

  onMount(async () => {
    try {
      const { style_url: current } = await getMap();
      choice = current === '' ? 'none' : current === OPEN_FREE_MAP_STYLE ? 'free' : 'own';
      if (choice === 'own') address = current;
      loaded = true;
    } catch {
      problem = 'The map setting could not be loaded. Reload the page to try again.';
    }
  });

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (saving) return;
    saving = true;
    saved = false;
    problem = '';
    try {
      await saveMap(style, auth.csrf_token);
      saved = true;
      onsaved?.();
    } catch (error) {
      problem = error instanceof APIError && error.code === 'invalid_map_style'
        ? 'This address cannot be used. Enter it in full, starting with https://'
        : error instanceof APIError && error.status === 401
          ? 'You have been signed out. Sign in again and repeat the change.'
          : 'The map could not be saved. Try again.';
    } finally {
      saving = false;
    }
  }
</script>

<section class="settings-view" aria-labelledby="map-settings-title">
  <header class="settings-heading"><h1 id="map-settings-title">Map</h1></header>

  <form class="settings-card settings-form" onsubmit={save} oninput={() => (saved = false)}>
    <fieldset disabled={!loaded || saving}>
      <legend>Which map does Places show?</legend>

      <label class="choice">
        <input type="radio" name="map" value="free" bind:group={choice} />
        <span>
          <strong>OpenFreeMap</strong>
          <small>
            A detailed map of the whole world, free and without an account. The browser requests the visible part of
            the map from openfreemap.org, so that service learns which areas are viewed. It receives no photos.
          </small>
        </span>
      </label>

      <label class="choice">
        <input type="radio" name="map" value="own" bind:group={choice} />
        <span>
          <strong>Another map</strong>
          <small>From your own map server or a provider you have an account with.</small>
        </span>
      </label>
      {#if choice === 'own'}
        <div class="field nested">
          <label for="map-style">Address of the map style</label>
          <input
            id="map-style" type="text" inputmode="url" bind:value={address} required maxlength="2048" autocomplete="off"
            spellcheck="false" placeholder="https://maps.example.org/style.json" aria-describedby="map-style-help"
          />
          <small id="map-style-help">
            A style for MapLibre. The map's tiles, fonts and icons have to come from the same server as the style.
          </small>
        </div>
      {/if}

      <label class="choice">
        <input type="radio" name="map" value="none" bind:group={choice} />
        <span>
          <strong>No map</strong>
          <small>Nothing is requested from other servers.</small>
        </span>
      </label>

      <div class="actions"><button class="primary-action" type="submit">{saving ? 'Saving…' : 'Save'}</button></div>
    </fieldset>

    {#if saved}
      <p class="form-message success" role="status">
        Saved.
        {#if style}
          <!-- A full page load, so that the browser learns which map server it may use. -->
          <a href="/?view=places" data-sveltekit-reload>Open the map</a>
        {/if}
      </p>
    {/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  </form>
</section>
