<script lang="ts">
  import { APIError, createUser, setMembership, type AuthenticatedSession, type LibraryDirectory, type Membership } from '../auth';
  import { t } from '../text';
  import { createLibrary } from './accounts';

  let { auth, libraries, onadded, oncancel }: {
    auth: AuthenticatedSession;
    libraries: LibraryDirectory[];
    onadded: (message: string) => void;
    oncancel: () => void;
  } = $props();

  let name = $state('');
  let username = $state('');
  let email = $state('');
  let password = $state('');
  let administrator = $state(false);
  let own = $state(false);
  let access = $state<Record<string, Membership['role'] | 'none'>>({});
  let busy = $state(false);
  let problem = $state('');

  const roles = ['none', 'viewer', 'contributor', 'manager', 'owner'] as const;
  /** The libraries of other people are their own matter. */
  const offered = $derived(libraries.length > 1 ? libraries.filter(({ members }) => members.some(({ user_id }) => user_id === auth.user.id)) : libraries);
  /** Somebody who is added is usually meant to use the one library there is. */
  const usual = $derived(offered.length === 1 ? 'contributor' : 'none');

  /** A library has the name of its owner, unless another one is called that. */
  function freeName(wanted: string) {
    const taken = libraries.map((library) => library.name.toLowerCase());
    let free = wanted;
    for (let number = 2; taken.includes(free.toLowerCase()); number++) {
      const end = ` ${number}`;
      free = [...wanted].slice(0, 200 - end.length).join('') + end; // The gallery takes no longer ones.
    }
    return free;
  }

  async function giveAccess(person: string) {
    for (const { library_id } of offered) {
      const role = access[library_id] ?? usual;
      // A second attempt may find a part of it done.
      if (role !== 'none') await setMembership(library_id, person, role, 'exact', undefined, auth.csrf_token);
    }
    if (own) await createLibrary(freeName(name.trim()), person);
  }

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
      onadded(await giveAccess(person.id).then(() => t.accounts.added(name.trim()), () => t.accounts.addedOnly(name.trim())));
    } catch (error) {
      const code = error instanceof APIError ? error.code : '';
      problem =
        code === 'identity_conflict' ? t.accounts.usernameTaken : code === 'invalid_identity_input' ? t.welcome.invalidAccount : t.accounts.addProblem;
    } finally {
      busy = false;
    }
  }
</script>

<form class="settings-card settings-form" onsubmit={submit} aria-labelledby="add-person">
  <h2 id="add-person">{t.accounts.add}</h2>
  <div class="field">
    <label for="person-name">{t.accounts.name}</label>
    <input id="person-name" bind:value={name} required maxlength="200" autocomplete="off" />
  </div>
  <div class="field">
    <label for="person-username">{t.accounts.username}</label>
    <input
      id="person-username" bind:value={username} required minlength="3" maxlength="64" pattern="[A-Za-z0-9][A-Za-z0-9._\-]*"
      title={t.welcome.usernameHelp} autocomplete="off" autocapitalize="none" spellcheck="false" aria-describedby="person-username-help"
    />
    <small id="person-username-help">{t.welcome.usernameHelp}</small>
  </div>
  <div class="field">
    <label for="person-password">{t.accounts.firstPassword}</label>
    <input
      id="person-password" type="password" bind:value={password} required minlength="12" maxlength="1024"
      autocomplete="new-password" aria-describedby="person-password-help"
    />
    <small id="person-password-help">{t.accounts.firstPasswordHelp}</small>
  </div>
  <div class="field">
    <label for="person-email">{t.accounts.email}</label>
    <input id="person-email" type="email" bind:value={email} maxlength="320" autocomplete="off" />
  </div>
  {#each offered as library (library.library_id)}
    <div class="field">
      <label for="access-{library.library_id}">{t.accounts.access(library.name)}</label>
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
    <input type="checkbox" bind:checked={own} />
    <span><strong>{t.libraries.own}</strong><small>{t.libraries.ownHelp}</small></span>
  </label>
  <label class="choice">
    <input type="checkbox" bind:checked={administrator} />
    <span><strong>{t.accounts.administrator}</strong><small>{t.accounts.administratorHelp}</small></span>
  </label>
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  <div class="actions">
    <button class="primary-action" type="submit" disabled={busy}>{busy ? t.accounts.adding : t.accounts.add}</button>
    <button class="quiet-action" type="button" disabled={busy} onclick={oncancel}>{t.common.cancel}</button>
  </div>
</form>
