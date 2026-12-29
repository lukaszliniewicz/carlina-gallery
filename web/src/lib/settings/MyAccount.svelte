<script lang="ts">
  import type { AuthenticatedSession, PublicConfig } from '../auth';
  import { language, languages, setLanguage, t, type Language } from '../text';
  import Devices from './Devices.svelte';
  import NextcloudAccounts from './NextcloudAccounts.svelte';
  import Password from './Password.svelte';

  let { auth, config }: { auth: AuthenticatedSession; config: PublicConfig } = $props();

  let devices = $state<Devices>();
  let problem = $state('');

  function speak(event: Event & { currentTarget: HTMLSelectElement }) {
    if (setLanguage(event.currentTarget.value as Language)) return;
    event.currentTarget.value = language;
    problem = t.myAccount.languageProblem;
  }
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
    <div class="settings-form">
      <div class="field">
        <label for="language">{t.myAccount.language}</label>
        <select id="language" value={language} aria-describedby="language-help" onchange={speak}>
          {#each Object.entries(languages) as [code, name] (code)}<option value={code} lang={code}>{name}</option>{/each}
        </select>
        <small id="language-help">{t.myAccount.languageHelp}</small>
        {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
      </div>
    </div>
  </section>
  {#if config.nextcloud_linking_enabled}<NextcloudAccounts {auth} />{/if}
  <Password username={auth.user.username} onchanged={() => devices?.load()} />
  <Devices bind:this={devices} />
</div>
