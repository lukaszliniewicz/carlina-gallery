<!-- Photos from Nextcloud, without a way through the settings: the server, the account, and then a folder. -->
<script lang="ts">
  import { onMount, tick } from 'svelte';
  import AddFolder from '../AddFolder.svelte';
  import { listConnectors, type AuthenticatedSession, type ConnectorAccount } from '../auth';
  import { keepTrying } from '../keep-trying';
  import NextcloudFlowAction from '../NextcloudFlowAction.svelte';
  import { session } from '../session.svelte';
  import { settingsProblem, settingsRequest } from '../settings-api';
  import type { SourceBinding } from '../sources';
  import { t } from '../text';
  import Explain from '../ui/Explain.svelte';
  import { addressesOf, findServer, isItself, nearby, type Server } from './nextcloud-address';

  let { auth, onadded }: { auth: AuthenticatedSession; onadded: (source: SourceBinding) => void } = $props();

  const words = $derived(t.setup.nextcloud);
  const administrator = $derived(auth.user.system_role === 'admin');
  const enabled = $derived(session.config?.nextcloud_linking_enabled);
  const usual = nearby(location.hostname);
  const id = $props.id();

  let accounts = $state.raw<ConnectorAccount[]>();
  type SavedServer = Server & { accounts: number };
  /** Without it, nobody can know whether another address would part people from their Nextcloud. */
  let server = $state.raw<SavedServer>();
  let late = $state<'gone' | 'problem'>();
  /** Another server is being chosen. That is only possible as long as nobody has an account from the present one. */
  let changing = $state(false);
  let address = $state('');
  let busy = $state<'' | 'use' | 'look'>('');
  let note = $state('');
  let problem = $state('');
  let part = $state<HTMLElement>();

  const usable = $derived(accounts?.filter(({ state }) => state === 'active') ?? []);
  const unprotected = $derived(/^\s*http:/i.test(address));

  let left = false;
  onMount(() => {
    if (enabled) void load();
    const stop = administrator ? keepTrying(() => settingsRequest<SavedServer>('nextcloud'), (found) => {
      server = found;
      late = undefined;
    }, (why) => (late = why)) : undefined;
    return () => {
      left = true;
      stop?.();
    };
  });

  async function load() {
    accounts = await listConnectors().then((answer) => answer.connectors, () => accounts ?? []);
  }

  /** The gallery tries an address before it keeps it. */
  async function use(event: SubmitEvent) {
    event.preventDefault();
    if (busy || !server) return;
    note = '';
    problem = '';
    if (isItself(address)) {
      problem = words.itself;
      return;
    }
    busy = 'use';
    try {
      const found = await findServer(addressesOf(address), auth.csrf_token);
      if (left) return;
      // Whoever has not typed http:// should first read what that means.
      const surprise = found.url.startsWith('http:') && !unprotected;
      address = found.url;
      if (surprise) {
        note = words.onlyPlain;
        return;
      }
      server = await settingsRequest('nextcloud', { method: 'PUT', csrfToken: auth.csrf_token, body: found });
      await session.refreshConfig();
      changing = false;
      await load();
      await goOn();
    } catch (error) {
      problem = settingsProblem(error, { ...t.nextcloudServer.problems, nextcloud_public_address: words.onlyAtHome }, t.nextcloudServer.testProblem);
    } finally {
      busy = '';
    }
  }

  async function look() {
    busy = 'look';
    note = '';
    problem = '';
    try {
      address = (await findServer(usual, auth.csrf_token)).url;
      note = words.found;
    } catch {
      note = words.notFound;
    } finally {
      busy = '';
    }
  }

  function connected({ connector }: { connector?: ConnectorAccount }) {
    problem = connector ? '' : t.myAccount.connectProblem;
    if (!connector) return;
    accounts = [connector, ...(accounts ?? []).filter(({ id }) => id !== connector.id)];
    void goOn();
  }

  /** The button of the last step is gone, so the keyboard goes on from the next one. */
  async function goOn() {
    await tick();
    part?.focus();
  }
</script>

<div class="part" tabindex="-1" bind:this={part}>
  {#if (!enabled || changing) && administrator}
    <form class="settings-form" onsubmit={use}>
      {#if server?.accounts}<p class="form-message notice">{t.nextcloudServer.turnsOnAgain(server.accounts)}</p>{/if}
      <fieldset disabled={busy !== ''}>
        <div class="field">
          <span class="heading">
            <label for="{id}-address">{words.address}</label>
            <Explain about={words.behind.about}>
              <p>{words.behind.access}</p>
              <p>{words.behind.files}</p>
              <p>{words.behind.others}</p>
            </Explain>
          </span>
          <input
            id="{id}-address" type="text" inputmode="url" bind:value={address} oninput={() => { note = ''; problem = ''; }} required maxlength="2048"
            autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="cloud.example.com" aria-describedby="{id}-help"
          />
          <small id="{id}-help">{words.addressHelp}</small>
        </div>
        <div class="actions">
          <button class="primary-action" type="submit" disabled={!server}>{busy === 'use' ? t.nextcloudServer.testing : words.use}</button>
          {#if usual.length}<button class="secondary-action" type="button" onclick={look}>{busy === 'look' ? words.looking : words.look}</button>{/if}
          {#if changing}<button class="quiet-action" type="button" onclick={() => { changing = false; problem = ''; }}>{t.common.cancel}</button>{/if}
        </div>
      </fieldset>
      <div class="settings-form" aria-live="polite">
        {#if late}<p>{late === 'gone' ? t.common.loadProblem : t.common.tryingAgain}</p>{/if}
        {#if note}<p>{note}</p>{/if}
        {#if unprotected}<p class="form-message">{t.nextcloudServer.notEncrypted}</p>{/if}
      </div>
    </form>
  {:else if usable.length}
    <AddFolder {auth} origins={usable.map((account) => ({ name: t.sources.inNextcloud(account.display_name || account.login_name), where: { account: account.id } }))} {onadded} />
  {:else if accounts}
    <p>
      {server?.url ? words.at(new URL(server.url).host) : ''} {words.account}
      {#if server && !server.accounts}<button class="text-action" type="button" onclick={() => { address = server!.url; changing = true; }}>{words.another}</button>{/if}
    </p>
    <NextcloudFlowAction intent="link" csrfToken={auth.csrf_token} label={t.myAccount.connect} main oncompleted={connected} />
  {:else}
    <p role="status">{t.common.loading}</p>
  {/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
</div>

<style>
  .part {
    display: grid;
    gap: 16px;
    outline: 0;
  }

  .heading {
    display: flex;
    align-items: center;
    gap: 10px;
  }
</style>
