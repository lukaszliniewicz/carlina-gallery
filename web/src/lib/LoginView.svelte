<script lang="ts">
  import { APIError, login, type AuthenticatedSession } from './auth';
  import CarlinaMark from './CarlinaMark.svelte';
  import NextcloudFlowAction from './NextcloudFlowAction.svelte';

  let {
    onauthenticated,
    nextcloudEnabled = false
  }: { onauthenticated: (session: AuthenticatedSession) => void; nextcloudEnabled?: boolean } = $props();
  let username = $state('');
  let password = $state('');
  let submitting = $state(false);
  let message = $state('');

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (submitting) return;
    submitting = true;
    message = '';
    try {
      const session = await login(username, password);
      password = '';
      onauthenticated(session);
    } catch (error) {
      password = '';
      message =
        error instanceof APIError && error.code === 'invalid_credentials'
          ? 'That username or password was not accepted.'
          : 'Carlina could not sign you in. Please try again.';
    } finally {
      submitting = false;
    }
  }

  function nextcloudAuthenticated(result: { authenticated?: true } & Record<string, unknown>) {
    if (
      result.authenticated === true &&
      typeof result.user === 'object' &&
      typeof result.session === 'object' &&
      Array.isArray(result.memberships) &&
      typeof result.csrf_token === 'string'
    ) {
      onauthenticated(result as AuthenticatedSession);
      return;
    }
    message = 'Nextcloud completed authorization but did not return a Carlina session.';
  }
</script>

<main class="auth-page">
  <section class="login-card" aria-labelledby="login-title">
    <CarlinaMark />
    <h1 id="login-title">Welcome to Carlina</h1>
    <p>Sign in to open your photographs, places, and searches.</p>

    <form onsubmit={submit}>
      <label>
        <span>Username</span>
        <input bind:value={username} name="username" autocomplete="username" required maxlength="64" />
      </label>
      <label>
        <span>Password</span>
        <input
          bind:value={password}
          name="password"
          type="password"
          autocomplete="current-password"
          required
          maxlength="1024"
        />
      </label>
      {#if message}<p class="form-message error" role="alert">{message}</p>{/if}
      <button class="primary-action" type="submit" disabled={submitting}>
        {submitting ? 'Signing in…' : 'Sign in'}
      </button>
    </form>
    {#if nextcloudEnabled}
      <div class="login-divider"><span>or</span></div>
      <NextcloudFlowAction
        intent="login"
        label="Continue with Nextcloud"
        oncompleted={nextcloudAuthenticated}
      />
    {/if}
    <small>Your session stays on this device and can be revoked at any time.</small>
  </section>
</main>
