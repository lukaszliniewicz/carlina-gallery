<script lang="ts">
  import { APIError, createFirstAdministrator, type AuthenticatedSession } from './auth';
  import CarlinaMark from './CarlinaMark.svelte';

  let {
    onauthenticated,
    onalreadyset
  }: {
    onauthenticated: (session: AuthenticatedSession) => void;
    /** Somebody else has created the administrator in the meantime. */
    onalreadyset: () => void;
  } = $props();

  let displayName = $state('');
  let username = $state('');
  let password = $state('');
  let repeatedPassword = $state('');
  let submitting = $state(false);
  let message = $state('');

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (submitting) return;
    if (password !== repeatedPassword) {
      message = 'The two passwords are different.';
      return;
    }
    submitting = true;
    message = '';
    try {
      const session = await createFirstAdministrator({
        username: username.trim().toLowerCase(),
        display_name: displayName.trim(),
        password
      });
      password = '';
      repeatedPassword = '';
      onauthenticated(session);
    } catch (error) {
      if (error instanceof APIError && error.code === 'setup_complete') {
        onalreadyset();
      } else if (error instanceof APIError && error.code === 'invalid_identity_input') {
        message = 'Please check the name, the username and the password.';
      } else {
        message = 'The account could not be created. Please try again.';
      }
    } finally {
      submitting = false;
    }
  }
</script>

<main class="auth-page">
  <section class="login-card" aria-labelledby="setup-title">
    <CarlinaMark />
    <h1 id="setup-title">Set up your gallery</h1>
    <p>Create your account. It manages the photo folders, the settings and the accounts of other people.</p>

    <form onsubmit={submit}>
      <label>
        <span>Your name</span>
        <input bind:value={displayName} name="display-name" autocomplete="name" required maxlength="200" />
      </label>
      <label>
        <span>Username</span>
        <input
          bind:value={username}
          name="username"
          autocomplete="username"
          autocapitalize="none"
          spellcheck="false"
          required
          minlength="3"
          maxlength="64"
          pattern="[A-Za-z0-9][A-Za-z0-9._\-]*"
          title="Letters without accents, digits, dots, hyphens and underscores"
        />
      </label>
      <label>
        <span>Password, at least 12 characters</span>
        <input
          bind:value={password}
          name="password"
          type="password"
          autocomplete="new-password"
          required
          minlength="12"
          maxlength="1024"
        />
      </label>
      <label>
        <span>Repeat the password</span>
        <input
          bind:value={repeatedPassword}
          name="repeated-password"
          type="password"
          autocomplete="new-password"
          required
          maxlength="1024"
        />
      </label>
      {#if message}<p class="form-message error" role="alert">{message}</p>{/if}
      <button class="primary-action" type="submit" disabled={submitting}>
        {submitting ? 'Creating your account…' : 'Create account'}
      </button>
    </form>
  </section>
</main>
