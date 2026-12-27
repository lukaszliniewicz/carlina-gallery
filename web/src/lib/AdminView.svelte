<script lang="ts">
  import {
    APIError,
    createUser,
    disableUser,
    listLibraryDirectory,
    listUsers,
    revokeMembership,
    setMembership,
    type AuthenticatedSession,
    type LibraryDirectory,
    type Membership,
    type SystemRole,
    type User
  } from './auth';

  let { auth }: { auth: AuthenticatedSession } = $props();
  let users = $state<User[]>([]);
  let libraries = $state<LibraryDirectory[]>([]);
  let loading = $state(true);
  let saving = $state(false);
  let message = $state('');
  let errorMessage = $state('');
  let username = $state('');
  let displayName = $state('');
  let email = $state('');
  let systemRole = $state<SystemRole>('user');
  let password = $state('');
  let accessDrafts = $state<Record<string, { role: Membership['role']; precision: Membership['location_precision'] }>>({});
  let newMembers = $state<Record<string, string>>({});
  let savingAccessKey = $state('');
  let accessMessage = $state('');
  let accessError = $state('');

  $effect(() => {
    void refresh();
  });

  async function refresh() {
    loading = true;
    errorMessage = '';
    try {
      const [people, directory] = await Promise.all([listUsers(), listLibraryDirectory()]);
      users = people.users;
      libraries = directory.libraries;
      const nextDrafts: typeof accessDrafts = {};
      for (const library of libraries) {
        for (const member of library.members) {
          nextDrafts[membershipKey(library.library_id, member.user_id)] = {
            role: member.role,
            precision: member.location_precision
          };
        }
      }
      accessDrafts = nextDrafts;
    } catch {
      errorMessage = 'The user list could not be loaded.';
    } finally {
      loading = false;
    }
  }

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (saving) return;
    saving = true;
    message = '';
    errorMessage = '';
    try {
      await createUser(
        {
          username,
          display_name: displayName,
          email: email || undefined,
          system_role: systemRole,
          password
        },
        auth.csrf_token
      );
      username = '';
      displayName = '';
      email = '';
      systemRole = 'user';
      password = '';
      message = 'The local account was created.';
      await refresh();
    } catch (error) {
      password = '';
      errorMessage =
        error instanceof APIError && error.code === 'identity_conflict'
          ? 'That username is already in use.'
          : error instanceof APIError && error.code === 'invalid_identity_input'
            ? error.message
            : 'The account could not be created.';
    } finally {
      saving = false;
    }
  }

  async function disable(user: User) {
    if (user.id === auth.user.id || user.state !== 'active') return;
    if (!confirm(`Disable ${user.display_name}? Their active sessions will end immediately.`)) return;
    errorMessage = '';
    try {
      await disableUser(user.id, auth.csrf_token);
      await refresh();
    } catch {
      errorMessage = 'The account could not be disabled.';
    }
  }

  const membershipKey = (libraryID: string, userID: string) => `${libraryID}:${userID}`;

  function updateAccessDraft(
    libraryID: string,
    userID: string,
    field: 'role' | 'precision',
    value: string
  ) {
    const key = membershipKey(libraryID, userID);
    const current = accessDrafts[key] ?? { role: 'viewer', precision: 'exact' };
    accessDrafts = {
      ...accessDrafts,
      [key]: { ...current, [field]: value }
    } as typeof accessDrafts;
  }

  function availableUsers(library: LibraryDirectory) {
    const memberIDs = new Set(library.members.map((member) => member.user_id));
    return users.filter((user) => user.state === 'active' && !memberIDs.has(user.id));
  }

  async function saveMember(library: LibraryDirectory, userID: string) {
    const key = membershipKey(library.library_id, userID);
    const draft = accessDrafts[key];
    if (!draft || savingAccessKey) return;
    savingAccessKey = key;
    accessMessage = '';
    accessError = '';
    try {
      await setMembership(
        library.library_id,
        userID,
        draft.role,
        draft.precision,
        auth.csrf_token
      );
      accessMessage = `Access to ${library.name} was updated.`;
      await refresh();
    } catch (error) {
      accessError =
        error instanceof APIError && error.code === 'identity_conflict'
          ? 'Every library must retain at least one active owner.'
          : 'Library access could not be updated.';
    } finally {
      savingAccessKey = '';
    }
  }

  async function addMember(library: LibraryDirectory) {
    const userID = newMembers[library.library_id];
    if (!userID || savingAccessKey) return;
    const key = membershipKey(library.library_id, userID);
    accessDrafts = {
      ...accessDrafts,
      [key]: { role: 'contributor', precision: 'exact' }
    };
    await saveMember(library, userID);
    newMembers = { ...newMembers, [library.library_id]: '' };
  }

  async function removeMember(library: LibraryDirectory, userID: string, displayName: string) {
    if (savingAccessKey || !confirm(`Remove ${displayName} from ${library.name}? Their source grants for this library will be revoked immediately.`)) return;
    const key = membershipKey(library.library_id, userID);
    savingAccessKey = key;
    accessMessage = '';
    accessError = '';
    try {
      await revokeMembership(library.library_id, userID, auth.csrf_token);
      accessMessage = `${displayName} was removed from ${library.name}.`;
      await refresh();
    } catch (error) {
      accessError =
        error instanceof APIError && error.code === 'identity_conflict'
          ? 'Every library must retain at least one active owner.'
          : 'Library access could not be removed.';
    } finally {
      savingAccessKey = '';
    }
  }
</script>

<section class="settings-view" aria-labelledby="users-title">
  <header class="settings-heading">
    <div><span class="eyebrow">Administration</span><h1 id="users-title">People and access</h1></div>
    <button class="secondary-action" type="button" onclick={refresh} disabled={loading}>Refresh</button>
  </header>

  <div class="admin-grid">
    <article class="settings-card">
      <span class="eyebrow">Local identity</span>
      <h2>Add a person</h2>
      <form class="admin-form" onsubmit={submit}>
        <label><span>Username</span><input name="username" bind:value={username} required minlength="3" maxlength="64" autocomplete="off" /></label>
        <label><span>Display name</span><input name="display_name" bind:value={displayName} required maxlength="200" autocomplete="off" /></label>
        <label><span>Email <small>optional</small></span><input name="email" bind:value={email} type="email" maxlength="320" autocomplete="off" /></label>
        <label><span>System role</span><select name="system_role" bind:value={systemRole}><option value="user">User</option><option value="admin">Administrator</option></select></label>
        <label><span>Initial password</span><input name="new_password" bind:value={password} type="password" required minlength="12" maxlength="1024" autocomplete="new-password" /></label>
        <button class="primary-action" type="submit" disabled={saving}>{saving ? 'Creating…' : 'Create account'}</button>
      </form>
      {#if message}<p class="form-message success" role="status">{message}</p>{/if}
      {#if errorMessage}<p class="form-message error" role="alert">{errorMessage}</p>{/if}
    </article>

    <article class="settings-card user-directory">
      <span class="eyebrow">Directory</span>
      <h2>{loading ? 'Loading people…' : `${users.length} ${users.length === 1 ? 'person' : 'people'}`}</h2>
      {#if !loading}
        <ul class="user-list">
          {#each users as user (user.id)}
            <li class:disabled={user.state === 'disabled'}>
              <span class="directory-avatar" aria-hidden="true">{user.display_name.slice(0, 2).toUpperCase()}</span>
              <div><strong>{user.display_name}</strong><span>@{user.username ?? 'external'} · {user.system_role}</span></div>
              <span class="state-chip">{user.state}</span>
              <button type="button" onclick={() => disable(user)} disabled={user.id === auth.user.id || user.state !== 'active'}>Disable</button>
            </li>
          {/each}
        </ul>
      {/if}
    </article>
  </div>

  <article class="settings-card access-directory">
    <div class="connector-heading">
      <div><span class="eyebrow">Library authorization</span><h2>Memberships</h2></div>
      <span class="settings-note">Roles control catalogue actions; location precision is enforced separately.</span>
    </div>
    {#if accessMessage}<p class="form-message success" role="status">{accessMessage}</p>{/if}
    {#if accessError}<p class="form-message error" role="alert">{accessError}</p>{/if}
    {#if !loading && libraries.length === 0}
      <p class="settings-note">No libraries are configured yet.</p>
    {:else}
      <div class="library-access-list">
        {#each libraries as library (library.library_id)}
          <section class="library-access-group" aria-labelledby={`library-${library.library_id}`}>
            <header>
              <div><h3 id={`library-${library.library_id}`}>{library.name}</h3><span>{library.library_key}</span></div>
              <span>{library.members.length} {library.members.length === 1 ? 'member' : 'members'}</span>
            </header>
            <ul>
              {#each library.members as member (member.user_id)}
                {@const key = membershipKey(library.library_id, member.user_id)}
                {@const draft = accessDrafts[key] ?? { role: member.role, precision: member.location_precision }}
                <li>
                  <div class="member-identity"><strong>{member.display_name}</strong><span>@{member.username ?? 'external'}</span></div>
                  <label><span>Role</span><select value={draft.role} onchange={(event) => updateAccessDraft(library.library_id, member.user_id, 'role', event.currentTarget.value)}>
                    <option value="owner">Owner</option><option value="manager">Manager</option><option value="contributor">Contributor</option><option value="viewer">Viewer</option>
                  </select></label>
                  <label><span>Locations</span><select value={draft.precision} onchange={(event) => updateAccessDraft(library.library_id, member.user_id, 'precision', event.currentTarget.value)}>
                    <option value="exact">Exact</option><option value="coarse">Coarse</option><option value="hidden">Hidden</option>
                  </select></label>
                  <div class="member-actions">
                    <button class="secondary-action" type="button" onclick={() => saveMember(library, member.user_id)} disabled={savingAccessKey !== ''}>{savingAccessKey === key ? 'Saving…' : 'Save'}</button>
                    <button class="quiet-action" type="button" onclick={() => removeMember(library, member.user_id, member.display_name)} disabled={savingAccessKey !== ''}>Remove</button>
                  </div>
                </li>
              {/each}
            </ul>
            {#if availableUsers(library).length > 0}
              <div class="add-member-row">
                <label><span>Add an active person</span><select value={newMembers[library.library_id] ?? ''} onchange={(event) => (newMembers = { ...newMembers, [library.library_id]: event.currentTarget.value })}>
                  <option value="">Choose a person</option>
                  {#each availableUsers(library) as candidate (candidate.id)}<option value={candidate.id}>{candidate.display_name} (@{candidate.username ?? 'external'})</option>{/each}
                </select></label>
                <button class="primary-action" type="button" onclick={() => addMember(library)} disabled={savingAccessKey !== '' || !newMembers[library.library_id]}>Add as contributor</button>
              </div>
            {/if}
          </section>
        {/each}
      </div>
    {/if}
  </article>
</section>
