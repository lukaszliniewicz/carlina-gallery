<script lang="ts">
  import type { AuthenticatedSession, PublicConfig } from '../auth';
  import { t } from '../text';
  import NextcloudAccounts from './NextcloudAccounts.svelte';

  let { auth, config }: { auth: AuthenticatedSession; config: PublicConfig } = $props();
</script>

<div class="settings-view">
  <section class="settings-card">
    <h2>{auth.user.display_name}</h2>
    {#if auth.user.system_role === 'admin'}<p>{t.myAccount.administrator}</p>{/if}
    <dl class="facts">
      {#if auth.user.username}<div><dt>{t.myAccount.username}</dt><dd>{auth.user.username}</dd></div>{/if}
      {#each auth.memberships as { library_id, library_name, role } (library_id)}
        <div><dt>{library_name}</dt><dd>{t.roles[role]}</dd></div>
      {/each}
    </dl>
  </section>
  {#if config.nextcloud_linking_enabled}<NextcloudAccounts {auth} />{/if}
</div>
