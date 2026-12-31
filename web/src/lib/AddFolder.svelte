<!-- The form for one more folder: where it is, which one, and what of it comes in. -->
<script lang="ts">
  import { tick } from 'svelte';
  import { APIError, type AuthenticatedSession } from './auth';
  import { choiceFrom, definitionOf, everything, isSame, mostRules, ruleProblem, rulesFrom, type Rules } from './folder-choice';
  import FolderPicker from './FolderPicker.svelte';
  import LeaveOut from './LeaveOut.svelte';
  import { createSource, type FolderOrigin, type SourceBinding } from './sources';
  import { t } from './text';

  let { auth, origins, onadded, oncancel }: {
    auth: AuthenticatedSession;
    /** Where folders can be: in accounts and on the server. At least one. */
    origins: { name: string; where: FolderOrigin }[];
    onadded: (source: SourceBinding) => void;
    oncancel?: () => void;
  } = $props();

  const keyOf = (where: FolderOrigin) => JSON.stringify(where);

  let saving = $state(false);
  let problem = $state('');
  /** The place that somebody has begun with stays the chosen one when the list grows. */
  // svelte-ignore state_referenced_locally
  let wanted = $state(keyOf(origins[0].where));
  let libraryID = $state('');
  /** The folder that is open in the list, once it is there. */
  let path = $state('');
  /** Where the list of folders begins after somebody has looked into the chosen one. */
  let begin = $state('');
  /** What of the chosen folder comes in, once somebody wants to leave something out. */
  let rules = $state.raw<Rules>();
  let form = $state<HTMLFormElement>();
  let left = false;
  $effect(() => () => void (left = true));

  const id = $props.id();
  const origin = $derived(origins.find(({ where }) => keyOf(where) === wanted) ?? origins[0]);
  const where = $derived(origin.where);
  const onServer = $derived('server' in where);
  const libraries = $derived(auth.memberships.filter(({ role }) => role === 'owner' || role === 'manager' || (role === 'contributor' && !onServer)));
  const library = $derived(libraries.some(({ library_id }) => library_id === libraryID) ? libraryID : (libraries[0]?.library_id ?? ''));

  const place = $derived(path === '/' ? origin.name : path.slice(path.lastIndexOf('/') + 1));
  const choice = $derived(rules && choiceFrom(rules));
  const empty = $derived(!!choice && !choice.all && ![...choice.folders.values()].some(Boolean));

  function startAgain(from = '') {
    begin = from;
    rules = undefined;
    problem = '';
  }

  async function leaveOut(wanted: boolean) {
    startAgain(path);
    if (wanted) rules = rulesFrom(everything);
    await tick();
    // The list of folders is still on its way, but the way up to all of them is there.
    form?.querySelector<HTMLElement>(wanted ? '.tree input' : '.walk button')?.focus();
  }

  async function add(event: SubmitEvent) {
    event.preventDefault();
    if (saving || !path || !library || empty) return;
    if (rules && rules.rules.length > mostRules) {
      problem = t.folderChoice.tooManyFolders;
      return;
    }
    const selection = rules && !isSame(rules, rulesFrom(everything)) ? definitionOf(rules) : undefined;
    saving = true;
    problem = '';
    try {
      const result = await createSource(
        'server' in where
          ? { kind: 'local_readonly', library_id: library, root_id: where.server, root_path: path, selection }
          : { kind: 'nextcloud_dav', library_id: library, connector_account_id: where.account, root_path: path, selection },
        auth.csrf_token
      );
      if (!left) onadded(result.grant ?? result.binding);
    } catch (error) {
      problem = ruleProblem(error) ?? ((error instanceof APIError && t.sources.problems[error.code]) || t.sources.addProblem);
    } finally {
      saving = false;
    }
  }
</script>

<form class="settings-form" bind:this={form} onsubmit={add} aria-label={t.sources.add}>
  <fieldset disabled={saving}>
    {#if origins.length > 1}
      <div class="field">
        <label for={`${id}-origin`}>{t.sources.where}</label>
        <select id={`${id}-origin`} value={keyOf(where)} onchange={(event) => { wanted = event.currentTarget.value; startAgain(); }}>
          {#each origins as { name, where } (keyOf(where))}<option value={keyOf(where)}>{name}</option>{/each}
        </select>
      </div>
    {/if}
    {#if rules}
      <div class="folders">
        <p class="hint">{t.folderChoice.help.gallery}</p>
        <LeaveOut origin={where} root={path} name={place} csrfToken={auth.csrf_token} bind:rules={() => rules!, (next) => { rules = next; }} disabled={saving} />
        <button class="text-action" type="button" onclick={() => leaveOut(false)}>{t.sources.another}</button>
      </div>
    {:else}
      <div class="folders">
        <FolderPicker origin={where} start={begin || (onServer ? '/' : '/Photos')} csrfToken={auth.csrf_token} bind:path />
        <p class="hint everything">{t.sources.everything} <button class="text-action" type="button" disabled={!path} onclick={() => leaveOut(true)}>{t.sources.leaveOut}</button></p>
      </div>
    {/if}
    {#if libraries.length > 1}
      <div class="field">
        <label for={`${id}-library`}>{t.sources.whose}</label>
        <select id={`${id}-library`} value={library} onchange={(event) => { libraryID = event.currentTarget.value; }}>
          {#each libraries as membership (membership.library_id)}<option value={membership.library_id}>{membership.library_name}</option>{/each}
        </select>
      </div>
    {/if}
    <div class="actions">
      <button class="primary-action" type="submit" disabled={!path || !library || empty}>{rules ? t.sources.addTicked : path && path !== '/' ? t.sources.addThis(place) : t.sources.addAll}</button>
      {#if oncancel}<button class="quiet-action" type="button" onclick={oncancel}>{t.common.cancel}</button>{/if}
    </div>
  </fieldset>
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
</form>

<style>
  .hint {
    color: var(--quiet);
  }

  .folders {
    display: grid;
    gap: 10px;
    justify-items: start;
  }

  .folders > button {
    min-height: 44px;
  }

  .folders > :global(.walk),
  .folders > :global(.tree) {
    width: 100%;
  }
</style>
