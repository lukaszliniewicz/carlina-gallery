<script lang="ts">
  import { onMount, tick } from 'svelte';
  import {
    claimBootstrap,
    createBootstrapAdministrator,
    getBootstrapStatus,
    type BootstrapClaimed
  } from './bootstrap';
  import { APIError } from './auth';
  import {
    passwordMismatchMessage,
    setupPhaseAfterAdministratorFailure,
    setupPhaseForStatus,
    type SetupPhase
  } from './setup-flow';
  import type { AuthenticatedSession } from './auth';

  let { onauthenticated }: { onauthenticated: (session: AuthenticatedSession) => void } = $props();

  let phase = $state<SetupPhase>('checking');
  let claimed = $state<BootstrapClaimed | null>(null);
  let proof = $state('');
  let username = $state('');
  let displayName = $state('');
  let email = $state('');
  let password = $state('');
  let passwordConfirmation = $state('');
  let submitting = $state(false);
  let message = $state('');
  let heading = $state<HTMLHeadingElement | null>(null);
  let errorMessage = $state<HTMLParagraphElement | null>(null);

  onMount(() => {
    void checkStatus();
  });

  async function checkStatus() {
    if (submitting) return;
    phase = 'checking';
    message = '';
    claimed = null;
    try {
      const status = await getBootstrapStatus();
      phase = setupPhaseForStatus(status);
      claimed = status.state === 'claimed' ? status : null;
    } catch {
      phase = 'unavailable';
      message = 'Carlina could not confirm setup availability.';
    }
    await focusHeading();
  }

  async function submitProof(event: SubmitEvent) {
    event.preventDefault();
    if (submitting) return;
    submitting = true;
    message = '';
    const submittedProof = proof;
    proof = '';
    try {
      claimed = await claimBootstrap(submittedProof);
      phase = 'claimed';
      await focusHeading();
    } catch {
      phase = 'unavailable';
      claimed = null;
      message = 'This setup proof is unavailable or has expired. Ask the operator to rotate the proof and try again.';
      await focusError();
    } finally {
      submitting = false;
    }
  }

  async function submitAdministrator(event: SubmitEvent) {
    event.preventDefault();
    if (submitting) return;
    const mismatch = passwordMismatchMessage(password, passwordConfirmation);
    if (mismatch) {
      message = mismatch;
      await focusError();
      return;
    }

    submitting = true;
    message = '';
    const administrator = {
      username,
      display_name: displayName,
      email,
      password
    };
    password = '';
    passwordConfirmation = '';
    try {
      const session = await createBootstrapAdministrator(administrator);
      onauthenticated(session);
    } catch (error) {
      if (error instanceof APIError && error.code === 'invalid_bootstrap_input') {
        message = 'Check the account details and password, then try again.';
        await focusError();
      } else {
        await recoverAdministratorState();
      }
    } finally {
      submitting = false;
    }
  }

  async function recoverAdministratorState() {
    try {
      const status = await getBootstrapStatus();
      phase = setupPhaseAfterAdministratorFailure(status);
      claimed = status.state === 'claimed' ? status : null;
      if (status.state === 'closed') {
        message = 'The administrator was created, but sign-in could not be completed. Sign in after the service recovers.';
        await focusHeading();
      } else if (status.state === 'claimed') {
        message = 'Carlina could not confirm the administrator request. Check the details and try again.';
        await focusError();
      } else {
        message = 'Setup is no longer available. Ask the operator to rotate the proof before trying again.';
        await focusError();
      }
    } catch {
      phase = 'unavailable';
      claimed = null;
      message = 'Carlina could not confirm whether setup completed. Check again before asking the operator to rotate the proof.';
      await focusError();
    }
  }

  async function focusHeading() {
    await tick();
    heading?.focus();
  }

  async function focusError() {
    await tick();
    errorMessage?.focus();
  }
</script>

<main class="auth-page setup-page">
  <section class="login-card setup-card" aria-labelledby="setup-title">
    <div class="login-mark" aria-hidden="true">✣</div>
    <span class="eyebrow">Operator setup</span>

    {#if phase === 'checking'}
      <h1 id="setup-title" tabindex="-1" bind:this={heading}>Checking setup…</h1>
      <p aria-live="polite">Confirming whether this browser can finish first-admin setup.</p>
    {:else if phase === 'claim'}
      <h1 id="setup-title" tabindex="-1" bind:this={heading}>Claim this setup</h1>
      <p>Paste the one-time proof supplied by the operator. It is never put in a link or saved by this browser.</p>
      <form onsubmit={submitProof}>
        <label>
          <span>Setup proof</span>
          <input
            bind:value={proof}
            name="setup-proof"
            autocomplete="off"
            autocapitalize="off"
            spellcheck="false"
            minlength="43"
            maxlength="43"
            required
            disabled={submitting}
          />
        </label>
        <button class="primary-action" type="submit" disabled={submitting}>
          {submitting ? 'Claiming…' : 'Continue'}
        </button>
      </form>
    {:else if phase === 'claimed'}
      <h1 id="setup-title" tabindex="-1" bind:this={heading}>Create the administrator</h1>
      <p>Choose the account that will manage people, sources, and gallery settings.</p>
      <form onsubmit={submitAdministrator}>
        <label>
          <span>Username</span>
          <input bind:value={username} name="username" autocomplete="username" maxlength="64" required disabled={submitting} />
        </label>
        <label>
          <span>Display name</span>
          <input bind:value={displayName} name="display-name" autocomplete="name" maxlength="200" required disabled={submitting} />
        </label>
        <label>
          <span>Email <em>(optional)</em></span>
          <input bind:value={email} name="email" type="email" autocomplete="email" maxlength="320" disabled={submitting} />
        </label>
        <label>
          <span>Password</span>
          <input bind:value={password} name="password" type="password" autocomplete="new-password" minlength="12" maxlength="1024" aria-describedby="setup-password-hint" required disabled={submitting} />
        </label>
        <label>
          <span>Confirm password</span>
          <input bind:value={passwordConfirmation} name="password-confirmation" type="password" autocomplete="new-password" minlength="12" maxlength="1024" aria-describedby="setup-password-hint" required disabled={submitting} />
        </label>
        <small id="setup-password-hint">Use at least 12 characters. Longer passphrases are welcome.</small>
        {#if message}
          <p class="form-message error" role="alert" tabindex="-1" bind:this={errorMessage}>{message}</p>
        {/if}
        <button class="primary-action" type="submit" disabled={submitting}>
          {submitting ? 'Creating administrator…' : 'Create administrator'}
        </button>
      </form>
      {#if claimed}
        <small>Claimed setup expires {new Date(claimed.expires_at).toLocaleString()}.</small>
      {/if}
    {:else if phase === 'closed'}
      <h1 id="setup-title" tabindex="-1" bind:this={heading}>Setup is complete</h1>
      <p>An administrator has already been created. Sign in to continue.</p>
      {#if message}
        <p class="form-message" role="status">{message}</p>
      {/if}
      <a class="primary-action setup-link-action" href="/">Go to sign in</a>
    {:else}
      <h1 id="setup-title" tabindex="-1" bind:this={heading}>Setup is unavailable</h1>
      <p>Ask the operator to rotate the setup proof, then return here with the new proof.</p>
      {#if message}
        <p class="form-message error" role="alert" tabindex="-1" bind:this={errorMessage}>{message}</p>
      {/if}
      <button class="secondary-action" type="button" onclick={checkStatus} disabled={submitting}>Check again</button>
    {/if}
  </section>
</main>
