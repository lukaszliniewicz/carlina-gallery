<!-- One person in the list, with what they may do in each library. A change is saved at once. -->
<script lang="ts">
  import { APIError, disableUser, revokeMembership, setMembership, type AuthenticatedSession, type LibraryDirectory, type Membership, type User } from '../auth';
  import { t } from '../text';
  import { allowPrograms, setPassword, switchOn } from './accounts';

  let { auth, person, libraries, onchanged }: {
    auth: AuthenticatedSession;
    person: User;
    libraries: LibraryDirectory[];
    onchanged: () => Promise<void>;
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

  async function change(act: () => Promise<unknown>, failure = t.people.accessProblem, done = '') {
    if (busy) return;
    busy = true;
    problem = message = '';
    try {
      await act();
      question = undefined;
      if (done) message = done;
    } catch (error) {
      problem = error instanceof APIError && error.code === 'identity_conflict' ? t.people.lastOwner : failure;
      refused += 1;
    } finally {
      await onchanged();
      busy = false;
    }
  }

  function choose(library: LibraryDirectory, role: Membership['role'] | 'none', precision: Membership['location_precision']) {
    if (role !== 'none') return change(() => setMembership(library.library_id, person.id, role, precision, auth.csrf_token), undefined, t.people.saved(person.display_name));
    question = {
      title: t.people.removeQuestion(person.display_name, library.name),
      help: t.people.removeHelp,
      answer: t.people.remove,
      act: () => revokeMembership(library.library_id, person.id, auth.csrf_token),
      problem: t.people.accessProblem
    };
  }

  function givePassword(event: SubmitEvent) {
    event.preventDefault();
    return change(async () => {
      await setPassword(person.id, password ?? '');
      password = undefined;
      message = t.people.passwordSet(person.display_name);
    }, t.people.passwordProblem);
  }

  function askToDisable() {
    question = {
      title: t.people.disableQuestion(person.display_name),
      help: t.people.disableHelp,
      answer: t.people.disable,
      act: () => disableUser(person.id, auth.csrf_token),
      problem: t.people.disableProblem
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
      person.system_role === 'admin' ? t.people.isAdministrator : '',
      person.id === auth.user.id ? t.people.you : '',
      active ? '' : t.people.disabled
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
          <label for="{id}-{library.library_id}">{t.people.access(library.name)}</label>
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
            <label for="{id}-{library.library_id}-places">{t.people.places(library.name)}</label>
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
        <label for="{id}-more">{t.people.moreAccess}</label>
        {#key [refused, others]}
          <select
            id="{id}-more" disabled={busy}
            onchange={({ currentTarget }) => { const library = others.find(({ library_id }) => library_id === currentTarget.value); if (library) void choose(library, 'viewer', 'exact'); }}
          >
            <option value="">{t.people.chooseLibrary}</option>
            {#each others as { library_id, name } (library_id)}<option value={library_id}>{name}</option>{/each}
          </select>
        {/key}
      </div>
    {/if}
    {#if person.programs !== undefined && person.system_role !== 'admin'}
      {#key refused}
        <label class="choice">
          <input type="checkbox" checked={person.programs} disabled={busy} onchange={(event) => change(() => allowPrograms(person.id, event.currentTarget.checked))} />
          <span><strong>{t.people.programs}</strong><small>{t.people.programsHelp}</small></span>
        </label>
      {/key}
    {/if}
    {#if password !== undefined}
      <form class="question" onsubmit={givePassword}>
        <div class="field">
          <label for="{id}-password">{t.people.newPassword(person.display_name)}</label>
          <!-- svelte-ignore a11y_autofocus (somebody has just asked for this field) -->
          <input
            id="{id}-password" type="password" bind:value={password} required minlength="12" maxlength="1024" autocomplete="new-password"
            autofocus aria-describedby="{id}-password-help"
          />
          <small id="{id}-password-help">{t.people.newPasswordHelp}</small>
        </div>
        <div class="actions">
          <button class="primary-action" disabled={busy}>{t.people.setPassword}</button>
          <button class="secondary-action" type="button" disabled={busy} onclick={() => (password = undefined)}>{t.common.cancel}</button>
        </div>
      </form>
    {:else if person.id !== auth.user.id}
      <div class="actions">
        <button class="secondary-action" type="button" disabled={busy} onclick={() => { password = ''; message = ''; }}>{t.people.setPassword}</button>
        <button class="secondary-action" type="button" disabled={busy} onclick={askToDisable}>{t.people.disable}</button>
      </div>
    {/if}
  {:else}
    <p>{t.people.enableHelp}</p>
    <div class="actions">
      <button class="secondary-action" type="button" disabled={busy} onclick={() => change(() => switchOn(person.id), t.people.enableProblem)}>{t.people.enable}</button>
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
