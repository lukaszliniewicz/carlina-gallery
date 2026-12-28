<!-- For a folder on the server that Nextcloud shows as well: which one it is there, so that Nextcloud hears of changes. -->
<script lang="ts">
  import { APIError, type ConnectorAccount } from './auth';
  import FolderPicker from './FolderPicker.svelte';
  import { momentOf } from './source-status';
  import { forgetNextcloudFolder, setNextcloudFolder, type LocalReadonlySource } from './sources';
  import { t } from './text';
  import Dialog from './ui/Dialog.svelte';

  let { source, name, accounts, csrfToken, onchanged }: {
    source: LocalReadonlySource;
    name: string;
    /** Those of the person who is signed in */
    accounts: ConnectorAccount[];
    csrfToken: string;
    onchanged: () => void;
  } = $props();

  const id = $props.id();
  const told = $derived(source.nextcloud_folder);
  let choosing = $state(false);
  let wanted = $state('');
  let path = $state('');
  let busy = $state(false);
  let problem = $state('');

  const account = $derived(accounts.some((one) => one.id === wanted) ? wanted : (accounts[0]?.id ?? ''));
  const nameOf = (path: string) => path.slice(path.lastIndexOf('/') + 1) || t.sources.allFiles;

  async function run(action: () => Promise<unknown>) {
    busy = true;
    problem = '';
    try {
      await action();
      choosing = false;
      onchanged();
    } catch (error) {
      problem = (error instanceof APIError && t.tellNextcloud.problems[error.code]) || t.tellNextcloud.problem;
    } finally {
      busy = false;
    }
  }
</script>

<section aria-labelledby={id}>
  <h3 {id}>{t.tellNextcloud.title}</h3>
  {#if told}
    <p><strong>{t.sources.inNextcloud(told.account)}, {told.path === '/' ? t.sources.allFiles : told.path.slice(1)}</strong></p>
    {#if told.problem}<p class="form-message error">{t.tellNextcloud.problems[told.problem] ?? t.tellNextcloud.other}</p>
    {:else}<p>{told.worked_at ? t.tellNextcloud.worked(momentOf(told.worked_at)) : t.tellNextcloud.waits}</p>{/if}
  {:else}
    <p>{t.tellNextcloud.help}</p>
    {#if !accounts.length}<p>{t.tellNextcloud.connectFirst} <a class="text-action" href="/settings/account">{t.sources.toAccount}</a></p>{/if}
  {/if}
  <div class="actions">
    {#if accounts.length}
      <button class="secondary-action" type="button" disabled={busy} onclick={() => { problem = ''; choosing = true; }}>
        {told ? t.tellNextcloud.another : t.tellNextcloud.choose}
      </button>
    {/if}
    {#if told}
      <button class="quiet-action" type="button" disabled={busy} onclick={() => run(() => forgetNextcloudFolder(source.id, csrfToken))}>{t.tellNextcloud.stop}</button>
    {/if}
  </div>
  {#if problem && !choosing}<p class="form-message error" role="alert">{problem}</p>{/if}
</section>

{#if choosing}
  <Dialog title={t.tellNextcloud.question(name)} onclose={() => (choosing = false)}>
    <div class="folder">
      <p>{t.tellNextcloud.compares}</p>
      {#if accounts.length > 1}
        <div class="field">
          <label for={`${id}-account`}>{t.tellNextcloud.account}</label>
          <select id={`${id}-account`} value={account} onchange={(event) => (wanted = event.currentTarget.value)}>
            {#each accounts as one (one.id)}<option value={one.id}>{one.display_name || one.login_name}</option>{/each}
          </select>
        </div>
      {/if}
      <FolderPicker origin={{ account }} {csrfToken} bind:path />
      {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    </div>
    <div class="actions">
      <button class="primary-action" type="button" disabled={!path || busy} onclick={() => run(() => setNextcloudFolder(source.id, account, path, csrfToken))}>
        {busy ? t.tellNextcloud.comparing : t.tellNextcloud.take(nameOf(path))}
      </button>
      <button class="secondary-action" type="button" onclick={() => (choosing = false)}>{t.common.cancel}</button>
    </div>
  </Dialog>
{/if}

<style>
  section {
    display: grid;
    padding: 14px 0 12px;
    gap: 8px;
  }

  .folder {
    display: grid;
    gap: 14px;
  }

  h3 {
    font-size: 16px;
  }

  strong {
    overflow-wrap: anywhere;
  }
</style>
