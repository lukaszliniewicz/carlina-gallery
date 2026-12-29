<script lang="ts">
  import { onMount } from 'svelte';
  import { disconnectNextcloud, listConnectors, type AuthenticatedSession, type ConnectorAccount } from '../auth';
  import NextcloudFlowAction from '../NextcloudFlowAction.svelte';
  import { t } from '../text';

  let { auth }: { auth: AuthenticatedSession } = $props();

  let accounts = $state<ConnectorAccount[]>();
  let message = $state('');
  let problem = $state('');
  let asking = $state('');
  let busy = $state(false);

  const name = (account: ConnectorAccount) => account.display_name || account.login_name;

  onMount(async () => {
    try {
      const { connectors } = await listConnectors();
      // Somebody can have connected one while the list was on its way.
      const newer = accounts ?? [];
      accounts = [...newer, ...connectors.filter(({ id }) => !newer.some((one) => one.id === id))];
    } catch {
      problem = t.common.loadProblem;
    }
  });

  function connected({ connector }: { connector?: ConnectorAccount }) {
    problem = connector ? '' : t.myAccount.connectProblem;
    if (!connector) return;
    accounts = [connector, ...(accounts ?? []).filter(({ id }) => id !== connector.id)];
    message = t.myAccount.connected(name(connector));
  }

  async function disconnect(account: ConnectorAccount) {
    busy = true;
    message = '';
    problem = '';
    try {
      const { remote_cleanup_pending: later } = await disconnectNextcloud(account.id, auth.csrf_token);
      accounts = accounts?.filter(({ id }) => id !== account.id);
      message = later ? t.myAccount.disconnectedLater : t.myAccount.disconnected;
      asking = '';
    } catch {
      problem = t.myAccount.disconnectProblem;
    } finally {
      busy = false;
    }
  }
</script>

<section class="settings-card" aria-labelledby="nextcloud-accounts">
  <h2 id="nextcloud-accounts">{t.myAccount.nextcloud}</h2>
  <p>{t.myAccount.nextcloudHelp}</p>
  {#if accounts?.length}
    <ul>
      {#each accounts as account (account.id)}
        <li>
          {#if asking === account.id}
            <p><strong>{t.myAccount.disconnectQuestion(name(account))}</strong> {t.myAccount.disconnectHelp}</p>
            <div class="actions">
              <button class="danger-action" type="button" disabled={busy} onclick={() => disconnect(account)}>{t.myAccount.disconnect}</button>
              <button class="quiet-action" type="button" disabled={busy} onclick={() => (asking = '')}>{t.common.cancel}</button>
            </div>
          {:else}
            <div class="account">
              <p><strong>{name(account)}</strong><span>{new URL(account.server_url).host}</span></p>
              <button class="secondary-action" type="button" onclick={() => (asking = account.id)}>{t.myAccount.disconnect}</button>
            </div>
            {#if account.state !== 'active'}<p class="form-message error">{t.myAccount.reconnect}</p>{/if}
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
  {#if message}<p class="form-message success" role="status">{message}</p>{/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  <NextcloudFlowAction intent="link" csrfToken={auth.csrf_token} label={t.myAccount.connect} oncompleted={connected} disabled={busy} />
</section>

<style>
  ul {
    display: grid;
    margin: 0;
    padding: 0;
    gap: 14px;
    list-style: none;
  }

  li {
    display: grid;
    gap: 12px;
  }

  .account {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }

  span {
    display: block;
    color: var(--quiet);
  }
</style>
