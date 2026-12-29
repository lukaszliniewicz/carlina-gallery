<script lang="ts">
  import { APIError, createFirstAdministrator } from '../auth';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Welcome from './Welcome.svelte';

  let name = $state('');
  let username = $state('');
  let password = $state('');
  let repeated = $state('');
  let busy = $state(false);
  let problem = $state('');

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (busy) return;
    if (password !== repeated) {
      problem = t.welcome.differentPasswords;
      return;
    }
    busy = true;
    problem = '';
    try {
      session.signedIn(
        await createFirstAdministrator({ username: username.trim().toLowerCase(), display_name: name.trim(), password })
      );
    } catch (error) {
      const code = error instanceof APIError ? error.code : '';
      // Somebody else has created the administrator in the meantime.
      if (code === 'setup_complete') session.phase = 'signed out';
      else if (code === 'setup_closed') session.phase = 'closed';
      else problem = code === 'invalid_identity_input' ? t.welcome.invalidAccount : t.welcome.createProblem;
    } finally {
      busy = false;
    }
  }
</script>

<Welcome title={t.welcome.setUp}>
  <p>{t.welcome.setUpHelp}</p>
  <form onsubmit={submit}>
    <div class="field">
      <label for="name">{t.welcome.yourName}</label>
      <input id="name" name="display-name" bind:value={name} autocomplete="name" required maxlength="200" />
    </div>
    <div class="field">
      <label for="username">{t.welcome.username}</label>
      <input
        id="username" name="username" bind:value={username} autocomplete="username" autocapitalize="none" spellcheck="false"
        required minlength="3" maxlength="64" pattern="[A-Za-z0-9][A-Za-z0-9._\-]*" title={t.welcome.usernameHelp}
      />
    </div>
    <div class="field">
      <label for="password">{t.welcome.newPassword}</label>
      <input
        id="password" name="password" type="password" bind:value={password} autocomplete="new-password" required
        minlength="12" maxlength="1024" aria-describedby="password-help"
      />
      <small id="password-help">{t.welcome.newPasswordHelp}</small>
    </div>
    <div class="field">
      <label for="repeated">{t.welcome.repeatPassword}</label>
      <input id="repeated" name="repeated-password" type="password" bind:value={repeated} autocomplete="new-password" required maxlength="1024" />
    </div>
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    <button class="primary-action" type="submit" disabled={busy}>{busy ? t.welcome.creating : t.welcome.create}</button>
  </form>
</Welcome>

<style>
  form {
    display: grid;
    gap: 18px;
  }
</style>
