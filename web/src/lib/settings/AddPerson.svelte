<script lang="ts">
  import { APIError, createUser, setMembership, type AuthenticatedSession, type LibraryDirectory, type Membership } from '../auth';
  import { t } from '../text';

  let { auth, libraries, onadded, oncancel }: {
    auth: AuthenticatedSession;
    libraries: LibraryDirectory[];
    onadded: (name: string) => void;
    oncancel: () => void;
  } = $props();

  let name = $state('');
  let username = $state('');
  let email = $state('');
  let password = $state('');
  let administrator = $state(false);
  let access = $state<Record<string, Membership['role'] | 'none'>>({});
  let busy = $state(false);
  let problem = $state('');

  const roles = ['none', 'viewer', 'contributor', 'manager', 'owner'] as const;
  /** Somebody who is added is usually meant to use the one library there is. */
  const usual = $derived(libraries.length === 1 ? 'contributor' : 'none');

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (busy) return;
    busy = true;
    problem = '';
    try {
      const person = await createUser(
        {
          username: username.trim().toLowerCase(),
          display_name: name.trim(),
          email: email.trim() || undefined,
          system_role: administrator ? 'admin' : 'user',
          password
        },
        auth.csrf_token
      );
      for (const { library_id } of libraries) {
        const role = access[library_id] ?? usual;
        if (role !== 'none') await setMembership(library_id, person.id, role, 'exact', auth.csrf_token);
      }
      onadded(name.trim());
    } catch (error) {
      const code = error instanceof APIError ? error.code : '';
      problem =
        code === 'identity_conflict' ? t.people.usernameTaken : code === 'invalid_identity_input' ? t.welcome.invalidAccount : t.people.addProblem;
    } finally {
      busy = false;
    }
  }
</script>

<form class="settings-card settings-form" onsubmit={submit} aria-labelledby="add-person">
  <h2 id="add-person">{t.people.add}</h2>
  <div class="field">
    <label for="person-name">{t.people.name}</label>
    <input id="person-name" bind:value={name} required maxlength="200" autocomplete="off" />
  </div>
  <div class="field">
    <label for="person-username">{t.people.username}</label>
    <input
      id="person-username" bind:value={username} required minlength="3" maxlength="64" pattern="[A-Za-z0-9][A-Za-z0-9._\-]*"
      title={t.welcome.usernameHelp} autocomplete="off" autocapitalize="none" spellcheck="false" aria-describedby="person-username-help"
    />
    <small id="person-username-help">{t.welcome.usernameHelp}</small>
  </div>
  <div class="field">
    <label for="person-password">{t.people.firstPassword}</label>
    <input
      id="person-password" type="password" bind:value={password} required minlength="12" maxlength="1024"
      autocomplete="new-password" aria-describedby="person-password-help"
    />
    <small id="person-password-help">{t.people.firstPasswordHelp}</small>
  </div>
  <div class="field">
    <label for="person-email">{t.people.email}</label>
    <input id="person-email" type="email" bind:value={email} maxlength="320" autocomplete="off" />
  </div>
  {#each libraries as library (library.library_id)}
    <div class="field">
      <label for="access-{library.library_id}">{t.people.access(library.name)}</label>
      <select
        id="access-{library.library_id}" value={access[library.library_id] ?? usual}
        onchange={(event) => (access[library.library_id] = event.currentTarget.value as Membership['role'])}
      >
        {#each roles as role (role)}<option value={role}>{t.roles[role]}</option>{/each}
      </select>
      {#if t.roleHelp[access[library.library_id] ?? usual]}<p class="hint">{t.roleHelp[access[library.library_id] ?? usual]}</p>{/if}
    </div>
  {/each}
  <label class="choice">
    <input type="checkbox" bind:checked={administrator} />
    <span><strong>{t.people.administrator}</strong><small>{t.people.administratorHelp}</small></span>
  </label>
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  <div class="actions">
    <button class="primary-action" type="submit" disabled={busy}>{busy ? t.people.adding : t.people.add}</button>
    <button class="quiet-action" type="button" disabled={busy} onclick={oncancel}>{t.common.cancel}</button>
  </div>
</form>
