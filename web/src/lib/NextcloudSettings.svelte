<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession } from './auth';
  import { settingsProblem, settingsRequest } from './settings-api';
  import { t } from './text';

  type Server = { url: string; own_network: boolean };
  type SavedServer = Server & { accounts: number };

  let { auth }: { auth: AuthenticatedSession } = $props();

  let saved = $state<SavedServer | null>(null);
  let address = $state('');
  let ownNetwork = $state(false);
  let busy = $state<'' | 'save' | 'test'>('');
  let success = $state('');
  let problem = $state('');

  const server = $derived<Server>({ url: address.trim().replace(/\/+$/, ''), own_network: ownNetwork });
  const moves = $derived(Boolean(saved?.url && saved.accounts && server.url && server.url !== saved.url));
  const turnsOff = $derived(Boolean(saved?.url && !server.url));
  const turnsOnAgain = $derived(Boolean(saved && !saved.url && saved.accounts && server.url));

  onMount(async () => {
    try {
      show(await settingsRequest<SavedServer>('nextcloud'));
    } catch {
      problem = t.nextcloudServer.loadProblem;
    }
  });

  function show(current: SavedServer) {
    saved = current;
    address = current.url;
    ownNetwork = current.own_network;
  }

  function forgetResult() {
    success = '';
    problem = '';
  }

  async function test() {
    busy = 'test';
    forgetResult();
    try {
      const { version } = await settingsRequest<{ version: string }>('nextcloud/test', { method: 'POST', csrfToken: auth.csrf_token, body: server });
      success = t.nextcloudServer.tested(version);
    } catch (error) {
      problem = settingsProblem(error, t.nextcloudServer.problems, t.nextcloudServer.testProblem);
    } finally {
      busy = '';
    }
  }

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (busy) return;
    busy = 'save';
    forgetResult();
    try {
      show(await settingsRequest<SavedServer>('nextcloud', { method: 'PUT', csrfToken: auth.csrf_token, body: server }));
      success = saved?.url ? t.nextcloudServer.saved : t.nextcloudServer.savedOff;
    } catch (error) {
      problem = settingsProblem(error, t.nextcloudServer.problems, t.nextcloudServer.problem);
    } finally {
      busy = '';
    }
  }
</script>

<div class="settings-view">
  <form class="settings-card settings-form" onsubmit={save} oninput={forgetResult}>
    <fieldset disabled={!saved || busy !== ''}>
      <legend>{t.nextcloudServer.question}</legend>

      <div class="field">
        <label for="nextcloud-address">{t.nextcloudServer.address}</label>
        <input
          id="nextcloud-address" type="text" inputmode="url" bind:value={address} maxlength="2048" autocomplete="off"
          spellcheck="false" placeholder="https://cloud.example.com" aria-describedby="nextcloud-address-help nextcloud-notices"
        />
        <small id="nextcloud-address-help">{t.nextcloudServer.addressHelp}</small>
      </div>

      <div>
        <label class="choice">
          <input type="checkbox" bind:checked={ownNetwork} />
          <span>
            <strong>{t.nextcloudServer.ownNetwork}</strong>
            <small>{t.nextcloudServer.ownNetworkHelp}</small>
          </span>
        </label>
        <div id="nextcloud-notices" class="notices" aria-live="polite">
          {#if ownNetwork && /^http:/i.test(server.url)}<p class="form-message notice">{t.nextcloudServer.notEncrypted}</p>{/if}
          {#if moves}
            <p class="form-message notice">{t.nextcloudServer.moves(saved!.accounts)}</p>
          {:else if turnsOff}
            <p class="form-message notice">{t.nextcloudServer.turnsOff}</p>
          {:else if turnsOnAgain}
            <p class="form-message notice">{t.nextcloudServer.turnsOnAgain(saved!.accounts)}</p>
          {/if}
        </div>
      </div>

      <div class="actions">
        <button class="primary-action" type="submit">{busy === 'save' ? t.common.saving : t.common.save}</button>
        <button class="secondary-action" type="button" onclick={test} disabled={!server.url}>
          {busy === 'test' ? t.nextcloudServer.testing : t.nextcloudServer.test}
        </button>
      </div>
    </fieldset>

    {#if success}<p class="form-message success" role="status">{success}</p>{/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  </form>
</div>

<style>
  .notices p {
    margin-top: 20px;
  }
</style>
