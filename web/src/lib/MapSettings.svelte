<script lang="ts">
  import { onMount } from 'svelte';
  import { getMap, OPEN_FREE_MAP_STYLE, saveMap } from './maps';
  import { settingsProblem } from './settings-api';
  import { t } from './text';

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
      problem = t.mapSettings.loadProblem;
    }
  });

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (saving) return;
    saving = true;
    saved = false;
    problem = '';
    try {
      await saveMap(style);
      saved = true;
    } catch (error) {
      problem = settingsProblem(error, { invalid_map_style: t.mapSettings.invalid }, t.mapSettings.problem);
    } finally {
      saving = false;
    }
  }
</script>

<div class="settings-view">
  <form class="settings-card settings-form" onsubmit={save} oninput={() => (saved = false)}>
    <fieldset disabled={!loaded || saving}>
      <legend>{t.mapSettings.question}</legend>

      <label class="choice">
        <input type="radio" name="map" value="free" bind:group={choice} />
        <span>
          <strong>{t.mapSettings.free}</strong>
          <small>{t.mapSettings.freeHelp}</small>
        </span>
      </label>

      <label class="choice">
        <input type="radio" name="map" value="own" bind:group={choice} />
        <span>
          <strong>{t.mapSettings.own}</strong>
          <small>{t.mapSettings.ownHelp}</small>
        </span>
      </label>
      {#if choice === 'own'}
        <div class="field nested">
          <label for="map-style">{t.mapSettings.address}</label>
          <input
            id="map-style" type="text" inputmode="url" bind:value={address} required maxlength="2048" autocomplete="off"
            spellcheck="false" placeholder="https://maps.example.org/style.json" aria-describedby="map-style-help"
          />
          <small id="map-style-help">{t.mapSettings.addressHelp}</small>
        </div>
      {/if}

      <label class="choice">
        <input type="radio" name="map" value="none" bind:group={choice} />
        <span>
          <strong>{t.mapSettings.none}</strong>
          <small>{t.mapSettings.noneHelp}</small>
        </span>
      </label>

      <div class="actions"><button class="primary-action" type="submit">{saving ? t.common.saving : t.common.save}</button></div>
    </fieldset>

    {#if saved}
      <p class="form-message success" role="status">
        {t.common.saved}
        {#if style}
          <!-- A full page load, so that the browser learns which map server it may use. -->
          <a href="/places" data-sveltekit-reload>{t.mapSettings.openMap}</a>
        {/if}
      </p>
    {/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  </form>
</div>
