<!-- What is still on its way to the trash or back, and what did not work. Nextcloud has the last word on its files. -->
<script lang="ts">
  import { t } from '../text';
  import { message } from '../ui/message.svelte';
  import Picture from '../ui/Picture.svelte';
  import { moves, send, type Moves, type Refusal } from './changes';
  import { refreshLists } from './list.svelte';
  import { refusalWords } from './refusals';

  let known = $state.raw<Moves>({ pending: 0, problems: [] });
  let all = $state(false);
  let busy = $state(false);
  const few = 3;

  $effect(() => {
    const under = new AbortController();
    void look(under.signal);
    // Somebody who has just moved many photos watches them arrive.
    const again = setInterval(() => document.visibilityState === 'visible' && look(under.signal), 5000);
    return () => {
      clearInterval(again);
      under.abort();
    };
  });

  let asked = 0;
  let answered = 0;

  async function look(signal?: AbortSignal) {
    const turn = ++asked;
    try {
      const now = await moves(signal);
      // An older answer can come after a newer one.
      if (turn < answered) return;
      answered = turn;
      const changed = JSON.stringify(now) !== JSON.stringify(known);
      if (changed && known.pending) void refreshLists();
      if (changed) known = now;
    } catch {
      // The list of photos says it when the gallery does not answer.
    }
  }

  async function again() {
    busy = true;
    const reasons: Refusal[] = [];
    let refused = 0;
    try {
      for (const tried of ['trash', 'restore'] as const) {
        const photos = known.problems.filter((problem) => problem.tried === tried).map(({ photo }) => photo.id);
        if (!photos.length) continue;
        const outcome = await send({ photos, change: tried === 'trash' ? { trash: true } : { restore: true } });
        reasons.push(...outcome.refused.map(({ reason }) => reason));
        refused += outcome.refused_total;
      }
      if (refused) message.say(refusalWords(reasons, refused));
    } catch {
      message.say(t.done.problem);
    }
    await Promise.all([look(), refreshLists()]);
    busy = false;
  }
</script>

{#if known.pending || known.problems.length}
  <section aria-label={t.moves.title}>
    {#if known.pending}<p role="status">{t.moves.pending(known.pending)}</p>{/if}
    {#if known.problems.length}
      <h2>{t.moves.problems(known.problems.length)}</h2>
      <ul>
        {#each all ? known.problems : known.problems.slice(0, few) as { photo, tried, reason } (photo.id)}
          <li>
            <a href="/photo/{photo.id}{tried === 'restore' ? '?trash' : ''}" aria-label={photo.name}><Picture {photo} width={64} alt="" /></a>
            <span><b>{photo.name}</b>{t.moves.outcome[tried]} {t.moves.reasons[reason]}</span>
          </li>
        {/each}
      </ul>
      <div class="actions">
        <button class="secondary-action" type="button" disabled={busy} onclick={again}>{t.common.tryAgain}</button>
        {#if known.problems.length > few && !all}<button class="quiet-action" type="button" onclick={() => (all = true)}>{t.moves.all(known.problems.length)}</button>{/if}
      </div>
    {/if}
  </section>
{/if}

<style>
  section {
    display: grid;
    max-width: 640px;
    margin: 4px 72px 22px 8px;
    padding: 14px 16px;
    gap: 12px;
    border-radius: 8px;
    background: var(--panel);
  }

  h2 {
    font-size: 18px;
  }

  ul {
    display: grid;
    margin: 0;
    padding: 0;
    gap: 12px;
    list-style: none;
  }

  li {
    display: flex;
    gap: 14px;
  }

  a {
    flex: none;
    width: 64px;
    height: 64px;
    overflow: hidden;
    border-radius: 6px;
  }

  b {
    display: block;
    overflow-wrap: anywhere;
  }

  .secondary-action {
    background: var(--ground);
  }

  .actions {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }

  @media (max-width: 700px) {
    section {
      margin-inline: 12px;
    }
  }
</style>
