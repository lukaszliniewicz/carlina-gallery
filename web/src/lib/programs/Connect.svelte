<!-- Choosing what a program may do, before it gets its key. -->
<script lang="ts">
  import { session } from '../session.svelte';
  import { t } from '../text';
  import { connect, type Program, type Scope } from './api';
  import { choices, offered, type Choice } from './choices';

  let { onconnected, oncancel }: { onconnected: (program: Program & { key: string }) => void; oncancel: () => void } = $props();

  let name = $state('');
  let choice = $state<Choice | 'own'>('look');
  let own = $state<Scope[]>([...choices.look]);
  let days = $state(90);
  let busy = $state(false);
  let problem = $state('');

  const possible = $derived(offered(session.current?.user.system_role === 'admin'));

  function choose(next: Choice | 'own') {
    // Own ticks begin with what was chosen before.
    if (next === 'own' && choice !== 'own') own = [...choices[choice]];
    choice = next;
  }

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (busy) return;
    busy = true;
    problem = '';
    const wanted: Scope[] = choice === 'own' ? own : choices[choice];
    try {
      onconnected(await connect({ name: name.trim(), scopes: possible.filter((scope) => wanted.includes(scope)), days }));
    } catch {
      problem = t.programs.createProblem;
    } finally {
      busy = false;
    }
  }
</script>

<form class="settings-card settings-form" onsubmit={submit} aria-labelledby="connect-program">
  <h2 id="connect-program">{t.programs.connect}</h2>
  <div class="field">
    <label for="program-name">{t.programs.name}</label>
    <input id="program-name" bind:value={name} required maxlength="100" autocomplete="off" aria-describedby="program-name-help" />
    <small id="program-name-help">{t.programs.nameHelp}</small>
  </div>
  <fieldset>
    <legend>{t.programs.may}</legend>
    {#each Object.entries(t.programs.choices) as [value, [title, help]] (value)}
      <label class="choice">
        <input type="radio" name="choice" {value} checked={choice === value} onchange={() => choose(value as Choice | 'own')} />
        <span><strong>{title}</strong><small>{help}</small></span>
      </label>
    {/each}
    {#if choice === 'own'}
      <div class="own">
        {#each possible as scope (scope)}
          <label class="choice"><input type="checkbox" value={scope} bind:group={own} /><span>{t.programs.scopes[scope]}</span></label>
        {/each}
      </div>
    {/if}
  </fieldset>
  <div class="field">
    <label for="program-days">{t.programs.long}</label>
    <select id="program-days" bind:value={days}>
      {#each [30, 90, 365] as length (length)}<option value={length}>{t.programs.days(length)}</option>{/each}
    </select>
  </div>
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  <div class="actions">
    <button class="primary-action" type="submit" disabled={busy || (choice === 'own' && !own.length)}>{busy ? t.programs.creating : t.programs.create}</button>
    <button class="quiet-action" type="button" disabled={busy} onclick={oncancel}>{t.common.cancel}</button>
  </div>
</form>

<style>
  .own {
    display: grid;
    padding-left: 32px;
    gap: 14px;
  }

  select {
    max-width: 220px;
  }
</style>
