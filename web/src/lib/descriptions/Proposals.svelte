<!-- Tags that models would have liked to use. A person decides what becomes of each. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { suggestions, type Suggestion } from '../photos/changes';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import Picture from '../ui/Picture.svelte';
  import { proposals, settle, type Proposal } from './api';

  let { results }: { /** How many there are so far */ results: number } = $props();

  let known = $state.raw<Proposal[]>([]);
  let busy = $state('');
  let problem = $state(false);
  /** The proposal for which somebody looks for a tag that there is */
  let replacing = $state.raw<Proposal>();
  let text = $state('');
  let found = $state.raw<Suggestion[]>([]);
  /** The number of results for which the list was read */
  let counted = -1;
  /** A decision makes every list out of date that is still on its way. */
  let decisions = 0;

  $effect(() => {
    const under = new AbortController();
    // In a large library the server needs a moment for this.
    const load = () => {
      const now = untrack(() => results);
      if (now === counted || document.visibilityState !== 'visible') return;
      counted = now;
      const before = decisions;
      proposals(under.signal).then((tags) => { if (before === decisions) known = tags; }, () => (counted = -1));
    };
    load();
    const again = setInterval(load, 60_000);
    return () => {
      clearInterval(again);
      under.abort();
    };
  });

  $effect(() => {
    if (!replacing) return;
    const under = new AbortController();
    const soon = setTimeout(() => suggestions(text.trim(), { kind: 'any-tag' }, under.signal).then((tags) => (found = tags), () => {}), 150);
    return () => {
      clearTimeout(soon);
      under.abort();
    };
  });

  async function decide({ name }: Proposal, as: Parameters<typeof settle>[1]) {
    busy = name;
    problem = false;
    try {
      await settle(name, as);
      decisions += 1;
      counted = -1;
      known = known.filter((other) => other.name !== name);
    } catch {
      problem = true;
    } finally {
      busy = '';
      replacing = undefined;
    }
  }
</script>

{#if known.length}
  <section class="settings-card" aria-labelledby="proposed-tags">
    <h2 id="proposed-tags">{t.descriptions.proposed}</h2>
    <p class="settings-note">{t.descriptions.proposedHelp}</p>
    <ul>
      {#each known as proposal (proposal.name)}
        <li>
          <p><strong>{proposal.name}</strong><span>{t.photos.count(proposal.photos)}</span></p>
          <div class="samples">
            {#each proposal.samples as photo (photo.id)}<a href="/photo/{photo.id}"><Picture {photo} width={56} alt={photo.name} /></a>{/each}
          </div>
          <div class="actions">
            <button class="secondary-action" type="button" disabled={busy !== ''} aria-label={t.descriptions.addOf(proposal.name)} onclick={() => decide(proposal, 'new')}>{t.descriptions.add}</button>
            <button class="quiet-action" type="button" disabled={busy !== ''} aria-label={t.descriptions.useOf(proposal.name)} onclick={() => { replacing = proposal; text = ''; }}>{t.descriptions.use}</button>
            <button class="quiet-action" type="button" disabled={busy !== ''} aria-label={t.descriptions.ignoreOf(proposal.name)} onclick={() => decide(proposal, 'ignore')}>{t.descriptions.ignore}</button>
          </div>
        </li>
      {/each}
    </ul>
    {#if problem}<p class="form-message error" role="alert">{t.descriptions.problem}</p>{/if}
  </section>
{/if}
{#if replacing}
  {@const proposal = replacing}
  <Dialog title={t.descriptions.useWhich(proposal.name)} onclose={() => (replacing = undefined)}>
    <div class="field">
      <label for="other-tag">{t.actions.tags}</label>
      <input id="other-tag" bind:value={text} maxlength="100" autocomplete="off" />
    </div>
    <div class="found">
      {#each found as { label, condition } (condition.tag)}
        <button class="secondary-action" type="button" disabled={busy !== ''} onclick={() => decide(proposal, { tag: String(condition.tag) })}>{label}</button>
      {/each}
    </div>
  </Dialog>
{/if}

<style>
  ul {
    display: grid;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  li {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto auto;
    align-items: center;
    padding: 12px 0;
    gap: 8px 16px;
    border-top: 1px solid var(--line);
  }

  p span {
    display: block;
    color: var(--quiet);
  }

  .samples {
    display: flex;
    gap: 4px;
  }

  .samples a {
    width: 56px;
    height: 56px;
    overflow: hidden;
    border-radius: 6px;
  }

  .actions {
    gap: 4px;
  }

  .found {
    display: flex;
    flex-wrap: wrap;
    margin-top: 16px;
    gap: 8px;
  }

  @media (max-width: 700px) {
    li {
      grid-template-columns: minmax(0, 1fr) auto;
    }

    .actions {
      grid-column: 1 / -1;
    }
  }
</style>
