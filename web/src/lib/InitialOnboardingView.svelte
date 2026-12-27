<script lang="ts">
  import { tick } from 'svelte';
  import {
    APIError,
    createInitialLibrary,
    getSession,
    initialLibraryErrorMessage,
    type AuthenticatedSession
  } from './auth';

  let {
    auth,
    oncompleted
  }: {
    auth: AuthenticatedSession;
    oncompleted: (session: AuthenticatedSession) => void;
  } = $props();

  let name = $state('My photos');
  let submitting = $state(false);
  let refreshing = $state(false);
  let fieldError = $state('');
  let errorMessage = $state('');
  let successMessage = $state('');
  let canRefreshConflict = $state(false);
  let nameInput = $state<HTMLInputElement>();
  let errorNotice = $state<HTMLParagraphElement>();
  let successNotice = $state<HTMLParagraphElement>();

  async function focusError() {
    await tick();
    errorNotice?.focus();
  }

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (submitting || refreshing) return;

    const submittedName = name.trim();
    fieldError = '';
    errorMessage = '';
    successMessage = '';
    canRefreshConflict = false;
    if (submittedName.length < 1 || submittedName.length > 200) {
      fieldError = 'Enter a library name between 1 and 200 characters.';
      await tick();
      nameInput?.focus();
      return;
    }

    submitting = true;
    try {
      const result = await createInitialLibrary(submittedName, auth.csrf_token);
      const refreshed = await getSession();
      if (!refreshed.authenticated || refreshed.memberships.length === 0) {
        throw new Error('The session did not include the newly created library.');
      }
      successMessage = result.created ? 'Your first library is ready.' : 'Your library is ready.';
      await tick();
      successNotice?.focus();
      oncompleted(refreshed);
    } catch (error) {
      canRefreshConflict = error instanceof APIError && error.status === 409;
      errorMessage = initialLibraryErrorMessage(error);
      await focusError();
    } finally {
      submitting = false;
    }
  }

  async function refreshSession() {
    if (submitting || refreshing) return;
    refreshing = true;
    errorMessage = '';
    canRefreshConflict = false;
    try {
      const refreshed = await getSession();
      if (!refreshed.authenticated) throw new APIError('Your session has expired.', 401, 'session_expired');
      if (refreshed.memberships.length > 0) {
        oncompleted(refreshed);
        return;
      }
      errorMessage =
        'Another administrator may have created the first library. Ask its owner to grant you access, or sign out and use an account that already has access.';
      await focusError();
    } catch (error) {
      errorMessage = initialLibraryErrorMessage(error);
      await focusError();
    } finally {
      refreshing = false;
    }
  }
</script>

<section class="initial-library-onboarding" aria-labelledby="initial-library-title">
  <div class="initial-library-mark" aria-hidden="true">✣</div>
  <span class="eyebrow">First library</span>
  <h1 id="initial-library-title">Your photo library</h1>
  <p class="initial-library-intro">
    Name your library. You can connect sources and optional AI afterwards.
  </p>

  <form onsubmit={submit} aria-describedby="initial-library-help">
    <label for="initial-library-name">Library name</label>
    <input
      bind:this={nameInput}
      bind:value={name}
      id="initial-library-name"
      name="library-name"
      required
      minlength="1"
      maxlength="200"
      autocomplete="off"
      aria-invalid={fieldError ? 'true' : undefined}
      aria-describedby={fieldError ? 'initial-library-help initial-library-name-error' : 'initial-library-help'}
    />
    <p id="initial-library-help" class="initial-library-help">This name identifies the library throughout your gallery.</p>

    {#if fieldError}<p id="initial-library-name-error" class="form-message error" role="alert">{fieldError}</p>{/if}
    {#if errorMessage}<p bind:this={errorNotice} class="form-message error" role="alert" tabindex="-1">{errorMessage}</p>{/if}
    {#if successMessage}<p bind:this={successNotice} class="form-message success" role="status" tabindex="-1">{successMessage}</p>{/if}
    <button class="primary-action" type="submit" disabled={submitting || refreshing}>{submitting ? 'Creating library…' : 'Create library'}</button>
  </form>

  {#if canRefreshConflict}
    <button class="secondary-action initial-library-refresh" type="button" onclick={refreshSession} disabled={submitting || refreshing}>
      {refreshing ? 'Refreshing session…' : 'Refresh session'}
    </button>
  {/if}
</section>

<style>
  .initial-library-onboarding {
    width: min(800px, 100%);
    margin: clamp(28px, 6vh, 72px) auto;
    padding: clamp(28px, 5vw, 56px);
    border: 1px solid var(--line);
    border-radius: 12px;
    background: var(--paper-raised);
  }
  .initial-library-mark { margin-bottom: 24px; color: var(--purple); font-size: 30px; line-height: 1; }
  h1 { margin: 10px 0 18px; font-family: Georgia, 'Times New Roman', serif; font-size: clamp(36px, 5vw, 48px); font-weight: 400; letter-spacing: -0.035em; line-height: 1.12; }
  .initial-library-intro { max-width: 52ch; margin: 0 0 36px; color: var(--ink-soft); font-size: 16px; line-height: 1.75; }
  form { display: grid; gap: 12px; }
  form > label { color: var(--ink); font-size: 13px; font-weight: 600; }
  input { box-sizing: border-box; width: 100%; min-width: 0; min-height: 46px; margin-top: 8px; padding: 10px 13px; border: 1px solid var(--line-strong); border-radius: 6px; color: var(--ink); background: var(--paper-raised); font: inherit; font-size: 14px; }
  input:focus { outline: 2px solid var(--purple); outline-offset: 3px; }
  .initial-library-help { margin: 0 0 8px; color: var(--ink-soft); font-size: 13px; line-height: 1.7; }
  form > button[type='submit'] { justify-self: start; min-height: 48px; padding: 12px 28px; }
  .initial-library-refresh { margin-top: 20px; }
  @media (max-width: 620px) {
    .initial-library-onboarding { margin: 12px auto 28px; padding: 28px 20px; border-color: transparent; background: transparent; }
    .initial-library-intro { font-size: 15px; }
    form > button[type='submit'] { justify-self: stretch; }
  }
</style>
