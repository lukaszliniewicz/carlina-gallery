<!-- One person in the list, with what they may do in each library. A change is saved at once. -->
<script lang="ts">
  import { APIError, disableUser, revokeMembership, setMembership, type AuthenticatedSession, type LibraryDirectory, type Membership, type User } from '../auth';
  import { t } from '../text';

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
  /** Goes up when a choice was refused, so that the lists are drawn again with what is true. */
  let refused = $state(0);

  const id = $props.id();
  const roles = ['owner', 'manager', 'contributor', 'viewer', 'none'] as const;
  const precisions = ['exact', 'coarse', 'hidden'] as const;
  const active = $derived(person.state === 'active');
  const access = $derived(
    libraries.map((library) => ({ library, member: library.members.find(({ user_id }) => user_id === person.id) }))
  );

  async function change(act: () => Promise<unknown>, failure = t.people.accessProblem) {
    if (busy) return;
    busy = true;
    problem = '';
    try {
      await act();
      question = undefined;
    } catch (error) {
      problem = error instanceof APIError && error.code === 'identity_conflict' ? t.people.lastOwner : failure;
      refused += 1;
    } finally {
      await onchanged();
      busy = false;
    }
  }

  function choose(library: LibraryDirectory, role: Membership['role'] | 'none', precision: Membership['location_precision']) {
    if (role !== 'none') return change(() => setMembership(library.library_id, person.id, role, precision, auth.csrf_token));
    question = {
      title: t.people.removeQuestion(person.display_name, library.name),
      help: t.people.removeHelp,
      answer: t.people.remove,
      act: () => revokeMembership(library.library_id, person.id, auth.csrf_token),
      problem: t.people.accessProblem
    };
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
    {#if person.id !== auth.user.id}
      <div class="actions"><button class="secondary-action" type="button" disabled={busy} onclick={askToDisable}>{t.people.disable}</button></div>
    {/if}
  {/if}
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
    gap: 14px;
  }

  .question {
    display: grid;
    padding: 16px;
    gap: 14px;
    border-radius: 10px;
    background: var(--panel);
  }

  .question .secondary-action {
    background: var(--ground);
  }
</style>
