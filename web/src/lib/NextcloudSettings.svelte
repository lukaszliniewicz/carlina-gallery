<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession } from './auth';
  import { settingsProblem, settingsRequest } from './settings-api';

  type Server = { url: string; own_network: boolean };
  type SavedServer = Server & { accounts: number };

  let { auth }: { auth: AuthenticatedSession } = $props();

  let saved = $state<SavedServer | null>(null);
  let address = $state('');
  let ownNetwork = $state(false);
  let busy = $state<'' | 'save' | 'test'>('');
  let success = $state('');
  let problem = $state('');

  const problems: Record<string, string> = {
    invalid_nextcloud_address: 'This address cannot be used. Enter it as in the browser, for example https://cloud.example.com',
    nextcloud_unreachable: 'Nothing answers at this address. Check the spelling, and whether the server is running.',
    nextcloud_certificate: 'The server has no valid certificate for this address. The gallery needs one that browsers accept.',
    nextcloud_private_address: 'This address leads to your own network. Tick the box above and test again.',
    nextcloud_public_address: 'This address leads to the internet. Untick the box above and test again.',
    not_nextcloud: 'A server answers at this address, but it is not Nextcloud.',
    nextcloud_maintenance: 'Nextcloud is in maintenance mode. Try again when that is over.',
    nextcloud_address_in_use: 'Accounts of another Nextcloud already use this address, so these cannot move there.'
  };

  const server = $derived<Server>({ url: address.trim().replace(/\/+$/, ''), own_network: ownNetwork });
  const moves = $derived(Boolean(saved?.url && saved.accounts && server.url && server.url !== saved.url));
  const turnsOff = $derived(Boolean(saved?.url && !server.url));
  const turnsOnAgain = $derived(Boolean(saved && !saved.url && saved.accounts && server.url));

  onMount(async () => {
    try {
      show(await settingsRequest<SavedServer>('nextcloud'));
    } catch {
      problem = 'The Nextcloud setting could not be loaded. Reload the page to try again.';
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
      success = `Connected to Nextcloud ${version}.`;
    } catch (error) {
      problem = settingsProblem(error, problems, 'The connection could not be tested. Try again.');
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
      success = saved?.url
        ? 'Saved. Everyone can now connect their account under Account and libraries.'
        : 'Saved. The gallery no longer uses Nextcloud.';
    } catch (error) {
      problem = settingsProblem(error, problems, 'The server could not be saved. Try again.');
    } finally {
      busy = '';
    }
  }
</script>

<section class="settings-view" aria-labelledby="nextcloud-settings-title">
  <header class="settings-heading"><h1 id="nextcloud-settings-title">Nextcloud</h1></header>

  <form class="settings-card settings-form" onsubmit={save} oninput={forgetResult}>
    <fieldset disabled={!saved || busy !== ''}>
      <legend>Where is your Nextcloud?</legend>

      <div class="field">
        <label for="nextcloud-address">Address</label>
        <input
          id="nextcloud-address" type="text" inputmode="url" bind:value={address} maxlength="2048" autocomplete="off"
          spellcheck="false" placeholder="https://cloud.example.com" aria-describedby="nextcloud-address-help"
        />
        <small id="nextcloud-address-help">
          Each person connects their own account and chooses folders from it. Leave this empty if you do not use Nextcloud.
        </small>
      </div>

      <label class="choice">
        <input type="checkbox" bind:checked={ownNetwork} />
        <span>
          <strong>The server is in my own network</strong>
          <small>For a device at home, or one that you reach through a VPN such as Tailscale.</small>
        </span>
      </label>

      {#if moves}
        <p class="form-message notice">
          {saved?.accounts === 1 ? 'One account is' : `${saved?.accounts} accounts are`} connected at the present address.
          Change it only if the same Nextcloud has moved. Everyone then connects again, and photos, tags and albums stay.
        </p>
      {:else if turnsOff}
        <p class="form-message notice">
          The gallery then stops looking for new photos in Nextcloud. Accounts, tags and albums stay, and saving the same
          address again continues where it stopped.
        </p>
      {:else if turnsOnAgain}
        <p class="form-message notice">
          {saved?.accounts === 1 ? 'One account was' : `${saved?.accounts} accounts were`} connected before. With the same address
          they continue at once. Enter another one only if the same Nextcloud has moved. Everyone then connects again.
        </p>
      {/if}

      <div class="actions">
        <button class="primary-action" type="submit">{busy === 'save' ? 'Saving…' : 'Save'}</button>
        <button class="secondary-action" type="button" onclick={test} disabled={!server.url}>
          {busy === 'test' ? 'Testing…' : 'Test the connection'}
        </button>
      </div>
    </fieldset>

    {#if success}<p class="form-message success" role="status">{success}</p>{/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  </form>
</section>
