<script lang="ts">
  import { APIError, login, type AuthenticatedSession } from '../auth';
  import NextcloudFlowAction from '../NextcloudFlowAction.svelte';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Welcome from './Welcome.svelte';

  let username = $state('');
  let password = $state('');
  let busy = $state(false);
  let problem = $state('');
  let field = $state<HTMLInputElement>();

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (busy) return;
    busy = true;
    problem = '';
    try {
      session.signedIn(await login(username, password));
    } catch (error) {
      const code = error instanceof APIError ? error.code : '';
      problem = code === 'invalid_credentials' ? t.welcome.wrongPassword : code === 'too_many_sign_ins' ? t.welcome.tooMany : t.welcome.signInProblem;
    } finally {
      password = '';
      busy = false;
      field?.focus();
    }
  }

  function withNextcloud(result: Partial<AuthenticatedSession>) {
    if (result.authenticated) session.signedIn(result as AuthenticatedSession);
    else problem = t.welcome.signInProblem;
  }
</script>

<Welcome title={t.welcome.signIn}>
  {#if session.expired}<p role="status">{t.welcome.expired}</p>{/if}
  <form onsubmit={submit}>
    <div class="field">
      <label for="username">{t.welcome.username}</label>
      <!-- Signing in is all there is to do here. -->
      <!-- svelte-ignore a11y_autofocus -->
      <input
        id="username" name="username" bind:value={username} autocomplete="username" autocapitalize="none"
        spellcheck="false" required maxlength="64" autofocus
      />
    </div>
    <div class="field">
      <label for="password">{t.welcome.password}</label>
      <input
        bind:this={field} id="password" name="password" type="password" bind:value={password} autocomplete="current-password" required maxlength="1024"
      />
    </div>
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    <button class="primary-action" type="submit" disabled={busy}>{busy ? t.welcome.signingIn : t.welcome.signIn}</button>
  </form>
  {#if session.config?.nextcloud_linking_enabled}
    <NextcloudFlowAction intent="login" label={t.welcome.withNextcloud} oncompleted={withNextcloud} />
  {/if}
</Welcome>

<style>
  form {
    display: grid;
    gap: 18px;
  }
</style>
