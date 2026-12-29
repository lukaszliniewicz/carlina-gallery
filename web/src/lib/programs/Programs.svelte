<!-- The programs that work with the gallery in the name of this person. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { session } from '../session.svelte';
  import { locale, t } from '../text';
  import { disconnect, programs, type Program } from './api';
  import { choiceOf } from './choices';
  import Connect from './Connect.svelte';
  import Deeds from './Deeds.svelte';
  import Key from './Key.svelte';

  let known = $state.raw<Program[]>();
  let connecting = $state(false);
  let connected = $state.raw<Program & { key: string }>();
  /** The program about which somebody has been asked whether they mean it */
  let ending = $state('');
  let busy = $state(false);
  let problem = $state('');
  /** How often the list has been asked for. Only the latest answer counts. */
  let asked = 0;

  const administrator = $derived(session.current?.user.system_role === 'admin');
  const time = new Intl.DateTimeFormat(locale, { dateStyle: 'medium', timeStyle: 'short' });
  const day = new Intl.DateTimeFormat(locale, { dateStyle: 'long' });

  onMount(load);

  async function load() {
    const turn = ++asked;
    try {
      const latest = await programs();
      if (turn !== asked) return;
      known = latest;
      problem = '';
    } catch {
      if (turn === asked) problem = t.common.loadProblem;
    }
  }

  async function end({ id }: Program) {
    busy = true;
    problem = '';
    try {
      await disconnect(id);
      ending = '';
      await load();
    } catch {
      problem = t.programs.disconnectProblem;
    } finally {
      busy = false;
    }
  }

  function what({ scopes }: Program) {
    const choice = choiceOf(scopes, administrator);
    return choice ? t.programs.choices[choice][0] : scopes.map((scope) => t.programs.scopes[scope]).join(' · ');
  }

  function when({ ends }: Program) {
    const end = new Date(ends);
    return (end > new Date() ? t.programs.ends : t.programs.ended)(day.format(end));
  }
</script>

<div class="settings-view">
  {#if connected}
    <Key program={connected} onclose={() => { connected = undefined; }} />
  {:else if connecting}
    <Connect onconnected={(program) => { connected = program; connecting = false; void load(); }} oncancel={() => (connecting = false)} />
  {:else}
    <section class="settings-card">
      <p>{t.programs.help}</p>
      {#if known?.length}
        <ul>
          {#each known as program (program.id)}
            <li>
              <p>
                <strong>{program.name}</strong>
                <span>{what(program)}</span>
                <span>{program.used ? t.programs.used(time.format(new Date(program.used)), program.client) : t.programs.never}. {when(program)}.</span>
              </p>
              {#if ending === program.id}
                <button class="danger-action" type="button" disabled={busy} onclick={() => end(program)}>{t.programs.disconnectNow}</button>
              {:else}
                <button class="secondary-action" type="button" aria-label={t.programs.disconnectOf(program.name)} onclick={() => (ending = program.id)}>{t.programs.disconnect}</button>
              {/if}
            </li>
          {/each}
        </ul>
      {/if}
      {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
      <div class="actions"><button class="primary-action" type="button" onclick={() => { connecting = true; ending = ''; }}>{t.programs.connect}</button></div>
    </section>
    <Deeds />
  {/if}
</div>

<style>
  ul {
    display: grid;
    margin: 0;
    padding: 0;
    gap: 20px;
    list-style: none;
  }

  li {
    display: flex;
    align-items: start;
    justify-content: space-between;
    gap: 16px;
  }

  li button {
    flex: none;
  }

  span {
    display: block;
    color: var(--quiet);
  }
</style>
