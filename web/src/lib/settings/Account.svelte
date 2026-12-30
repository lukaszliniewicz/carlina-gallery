<!-- One person in the list, with what they may do in each library. A change is saved at once. -->
<script lang="ts">
  import { APIError, disableUser, revokeMembership, setMembership, type AuthenticatedSession, type LibraryDirectory, type Membership, type User } from '../auth';
  import { t } from '../text';
  import { allowPrograms, setPassword, switchOn } from './accounts';

  let { auth, person, libraries, onchanged }: {
    auth: AuthenticatedSession;
    person: User;
    libraries: LibraryDirectory[];
    /** Says whether the lists are up to date. */
    onchanged: () => Promise<boolean>;
  } = $props();

  type Question = { title: string; help: string; answer: string; act: () => Promise<unknown>; problem: string };

  let question = $state.raw<Question>();
  let busy = $state(false);
  let problem = $state('');
  let message = $state('');
  /** A new password for this person, while an administrator types it */
  let password = $state<string>();
  /** Goes up when a choice was refused, so that the lists are drawn again with what is true. */
  let refused = $state(0);

  const id = $props.id();
  const roles = ['owner', 'manager', 'contributor', 'viewer', 'none'] as const;
  const precisions = ['exact', 'coarse', 'hidden'] as const;
  const active = $derived(person.state === 'active');
  const access = $derived(
    libraries.map((library) => ({ library, member: library.members.find(({ user_id }) => user_id === person.id) }))
      .filter(({ member }) => member || libraries.length === 1)
  );
  /** Where everybody has a library of their own, most of them have nothing to do with this person. */
  const others = $derived(libraries.filter((library) => !access.some((one) => one.library === library)));

  async function change(act: () => Promise<unknown>, failure = t.accounts.accessProblem, done = '') {
    if (busy) return;
    busy = true;
    problem = message = '';
    let others = false;
    try {
      await act();
      question = undefined;
      if (done) message = done;
    } catch (error) {
      const code = error instanceof APIError ? error.code : '';
      others = code === 'access_changed';
      if (!others) problem = code === 'identity_conflict' ? t.accounts.lastOwner : failure;
      refused += 1;
    } finally {
      const seen = await onchanged();
      if (others) problem = seen ? t.accounts.accessChanged : t.accounts.accessChangedUnseen;
      busy = false;
    }
  }

  function choose(library: LibraryDirectory, role: Membership['role'] | 'none', precision: Membership['location_precision']) {
    const seen = library.members.find(({ user_id }) => user_id === person.id)?.revision ?? 0;
    if (role !== 'none') return change(() => setMembership(library.library_id, person.id, role, precision, seen, auth.csrf_token), undefined, t.accounts.saved(person.display_name));
    question = {
      title: t.accounts.removeQuestion(person.display_name, library.name),
      help: t.accounts.removeHelp,
      answer: t.accounts.remove,
      act: () => revokeMembership(library.library_id, person.id, auth.csrf_token),
      problem: t.accounts.accessProblem
    };
  }

  function givePassword(event: SubmitEvent) {
    event.preventDefault();
    return change(async () => {
      await setPassword(person.id, password ?? '');
      password = undefined;
      message = t.accounts.passwordSet(person.display_name);
    }, t.accounts.passwordProblem);
  }

  function askToDisable() {
    question = {
      title: t.accounts.disableQuestion(person.display_name),
      help: t.accounts.disableHelp,
      answer: t.accounts.disable,
      act: () => disableUser(person.id, auth.csrf_token),
      problem: t.accounts.disableProblem
    };
  }

  async function keep() {
    question = undefined;
    await onchanged();
  }
</script>

<li class={{ off: !active }} aria-labelledby="{id}-name">
  <h2 id="{id}-name">{person.display_name}</h2>
  <p>
    {[
      person.username,
      person.system_role === 'admin' ? t.accounts.isAdministrator : '',
      person.id === auth.user.id ? t.accounts.you : '',
      active ? '' : t.accounts.disabled
    ].filter(Boolean).join(', ')}
  </p>
  {#if question}
    <div class="question" role="group" aria-label={question.title}>
      <p><strong>{question.title}</strong> {question.help}</p>
      <div class="actions">
        <button class="danger-action" type="button" disabled={busy} onclick={() => question && change(question.act, question.problem)}>{question.answer}</button>
        <button class="secondary-action" type="button" disabled={busy} onclick={keep}>{t.common.cancel}</button>
      </div>
    </div>
  {:else if active}
    {#each access as { library, member } (`${library.library_id} ${refused}`)}
      <div class="access">
        <div class="field">
          <label for="{id}-{library.library_id}">{t.accounts.access(library.name)}</label>
          <select
            id="{id}-{library.library_id}" disabled={busy} value={member?.role ?? 'none'}
            onchange={(event) => choose(library, event.currentTarget.value as Membership['role'], member?.location_precision ?? 'exact')}
          >
            {#each roles as role (role)}<option value={role}>{t.roles[role]}</option>{/each}
          </select>
          {#if member}<p class="hint">{t.roleHelp[member.role]}</p>{/if}
        </div>
        {#if member}
          <div class="field">
            <label for="{id}-{library.library_id}-places">{t.accounts.places(library.name)}</label>
            <select
              id="{id}-{library.library_id}-places" disabled={busy} value={member.location_precision}
              onchange={(event) => choose(library, member.role, event.currentTarget.value as Membership['location_precision'])}
            >
              {#each precisions as precision (precision)}<option value={precision}>{t.precision[precision]}</option>{/each}
            </select>
          </div>
        {/if}
      </div>
    {/each}
    {#if others.length}
      <div class="field">
        <label for="{id}-more">{t.accounts.moreAccess}</label>
        {#key [refused, others]}
          <select
            id="{id}-more" disabled={busy}
            onchange={({ currentTarget }) => { const library = others.find(({ library_id }) => library_id === currentTarget.value); if (library) void choose(library, 'viewer', 'exact'); }}
          >
            <option value="">{t.accounts.chooseLibrary}</option>
            {#each others as { library_id, name } (library_id)}<option value={library_id}>{name}</option>{/each}
          </select>
        {/key}
      </div>
    {/if}
    {#if person.programs !== undefined && person.system_role !== 'admin'}
      {#key refused}
        <label class="choice">
          <input type="checkbox" checked={person.programs} disabled={busy} onchange={(event) => change(() => allowPrograms(person.id, event.currentTarget.checked))} />
          <span><strong>{t.accounts.programs}</strong><small>{t.accounts.programsHelp}</small></span>
        </label>
      {/key}
    {/if}
    {#if password !== undefined}
      <form class="question" onsubmit={givePassword}>
        <div class="field">
          <label for="{id}-password">{t.accounts.newPassword(person.display_name)}</label>
          <!-- svelte-ignore a11y_autofocus (somebody has just asked for this field) -->
          <input
            id="{id}-password" type="password" bind:value={password} required minlength="12" maxlength="1024" autocomplete="new-password"
            autofocus aria-describedby="{id}-password-help"
          />
          <small id="{id}-password-help">{t.accounts.newPasswordHelp}</small>
        </div>
        <div class="actions">
          <button class="primary-action" disabled={busy}>{t.accounts.setPassword}</button>
          <button class="secondary-action" type="button" disabled={busy} onclick={() => (password = undefined)}>{t.common.cancel}</button>
        </div>
      </form>
    {:else if person.id !== auth.user.id}
      <div class="actions">
        <button class="secondary-action" type="button" disabled={busy} onclick={() => { password = ''; message = ''; }}>{t.accounts.setPassword}</button>
        <button class="secondary-action" type="button" disabled={busy} onclick={askToDisable}>{t.accounts.disable}</button>
      </div>
    {/if}
  {:else}
    <p>{t.accounts.enableHelp}</p>
    <div class="actions">
      <button class="secondary-action" type="button" disabled={busy} onclick={() => change(() => switchOn(person.id), t.accounts.enableProblem)}>{t.accounts.enable}</button>
    </div>
  {/if}
  {#if message}<p class="form-message success" role="status">{message}</p>{/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
</li>

<style>
  li {
    display: grid;
    gap: 14px;
  }

  h2 + p {
    margin-top: -10px;
    color: var(--quiet);
  }

  .off h2 {
    color: var(--quiet);
  }

  .access {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
    align-items: start;
    gap: 14px;
  }
</style>
