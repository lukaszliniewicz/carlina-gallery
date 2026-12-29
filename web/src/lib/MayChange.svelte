<!-- What the gallery may do with the files in a folder on the server. What a change means is said before it is allowed. -->
<script lang="ts">
  import { APIError } from './auth';
  import { setMayChange, type LocalReadonlySource } from './sources';
  import { locale, t } from './text';
  import Dialog from './ui/Dialog.svelte';

  let { source, name, csrfToken, onchanged }: { source: LocalReadonlySource; name: string; csrfToken: string; onchanged: () => void } = $props();

  const id = $props.id();
  const others = $derived(new Intl.ListFormat(locale, { type: 'conjunction' }).format(source.also_in ?? []));
  let allowed = $derived(source.may_change ?? false);
  let asking = $state(false);
  let busy = $state(false);
  let saved = $state('');
  let problem = $state('');

  async function set(wanted: boolean) {
    asking = false;
    busy = true;
    saved = problem = '';
    try {
      allowed = (await setMayChange(source.id, wanted, csrfToken)).may_change ?? wanted;
      saved = allowed ? t.mayChange.on : t.mayChange.off;
      onchanged();
    } catch (error) {
      problem = (error instanceof APIError && t.mayChange.problems[error.code]) || t.mayChange.problem;
    } finally {
      busy = false;
    }
  }
</script>

<div class="ways" role="radiogroup" aria-label={t.mayChange.title}>
  <!-- The dot follows the answer of the server, and not the click. -->
  <label class="choice">
    <input type="radio" name={id} checked={!allowed} disabled={busy} onclick={(event) => { if (allowed) { event.preventDefault(); void set(false); } }} />
    <span><strong>{t.mayChange.look}</strong><small>{t.mayChange.lookHelp}</small></span>
  </label>
  <label class="choice">
    <input type="radio" name={id} checked={allowed} disabled={busy} onclick={(event) => { if (!allowed) { event.preventDefault(); asking = true; } }} />
    <span><strong>{t.mayChange.change}</strong><small>{t.mayChange.changeHelp}</small></span>
  </label>
  {#if busy}<p role="status">{t.mayChange.trying}</p>
  {:else if saved}<p class="form-message success" role="status">{saved}</p>
  {:else if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
</div>

{#if asking}
  <Dialog title={t.mayChange.question(name)} onclose={() => (asking = false)}>
    <ul>
      {#each t.mayChange.means(source.library_name, others) as line (line)}<li>{line}</li>{/each}
    </ul>
    <h3>{t.mayChange.nextcloud}</h3>
    <p>{t.mayChange.nextcloudHelp}</p>
    <div class="actions">
      <button class="primary-action" type="button" onclick={() => set(true)}>{t.mayChange.allow}</button>
      <button class="secondary-action" type="button" onclick={() => (asking = false)}>{t.common.cancel}</button>
    </div>
  </Dialog>
{/if}

<style>
  .ways {
    display: grid;
    padding-bottom: 8px;
    gap: 14px;
  }

  ul {
    display: grid;
    margin: 0;
    padding-left: 20px;
    gap: 8px;
    list-style: disc;
  }

  h3 {
    margin: 20px 0 6px;
    font-size: 16px;
  }
</style>
