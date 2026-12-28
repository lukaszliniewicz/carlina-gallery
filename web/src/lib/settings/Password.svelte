<script lang="ts">
  import { APIError } from '../auth';
  import { t } from '../text';
  import { changePassword } from './accounts';

  let { username, onchanged }: { username?: string; onchanged: () => void } = $props();

  let open = $state(false);
  let present = $state('');
  let next = $state('');
  let again = $state('');
  let busy = $state(false);
  let changed = $state(false);
  let problem = $state('');

  function close() {
    open = false;
    present = next = again = problem = '';
  }

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (busy) return;
    problem = next === again ? '' : t.welcome.differentPasswords;
    if (problem) return;
    busy = true;
    try {
      await changePassword(present, next);
      close();
      changed = true;
      onchanged();
    } catch (error) {
      const code = error instanceof APIError ? error.code : '';
      problem = code === 'wrong_password' ? t.password.wrong : code === 'invalid_identity_input' ? t.password.unsuitable : t.password.problem;
    } finally {
      busy = false;
    }
  }
</script>

<section class="settings-card" aria-labelledby="password">
  <h2 id="password">{t.password.title}</h2>
  {#if open}
    <form class="settings-form" onsubmit={submit}>
      <!-- Password managers want to know whose password this is. -->
      <input type="text" autocomplete="username" value={username} readonly hidden />
      <div class="field">
        <label for="present-password">{t.password.present}</label>
        <input id="present-password" type="password" bind:value={present} required maxlength="1024" autocomplete="current-password" />
      </div>
      <div class="field">
        <label for="next-password">{t.password.next}</label>
        <input
          id="next-password" type="password" bind:value={next} required minlength="12" maxlength="1024" autocomplete="new-password"
          aria-describedby="next-password-help"
        />
        <small id="next-password-help">{t.welcome.newPasswordHelp}</small>
      </div>
      <div class="field">
        <label for="next-password-again">{t.password.again}</label>
        <input id="next-password-again" type="password" bind:value={again} required maxlength="1024" autocomplete="new-password" />
      </div>
      {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
      <div class="actions">
        <button class="primary-action" disabled={busy}>{t.password.change}</button>
        <button class="quiet-action" type="button" disabled={busy} onclick={close}>{t.common.cancel}</button>
      </div>
    </form>
  {:else}
    {#if changed}<p class="form-message success" role="status">{t.password.changed}</p>{/if}
    <div class="actions">
      <button class="secondary-action" type="button" onclick={() => { open = true; changed = false; }}>{t.password.change}</button>
    </div>
  {/if}
</section>
