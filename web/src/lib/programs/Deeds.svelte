<!-- What programs have changed, or everything that has happened to files, the newest first, with the way back. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { APIError } from '../auth';
  import { folderProblem } from '../folders/doing.svelte';
  import { takeBack } from '../photos/changes';
  import { refusalWords } from '../photos/refusals';
  import { locale, t } from '../text';
  import Picture from '../ui/Picture.svelte';
  import { deeds, type Deed } from './api';
  import { sentence } from './sentence';

  /** Changes of files are there also if the person has made them without a program. */
  let { files = false }: { files?: boolean } = $props();

  let known = $state.raw<Deed[]>();
  let next = $state<string>();
  let busy = $state('');
  let fetching = $state(false);
  /** What went wrong, and with which deed. Without one, the list could not be loaded. */
  let problem = $state.raw<{ id?: string; text: string }>();
  /** What an undo has left as it was, by the deeds. */
  let left = $state.raw<Record<string, string>>({});

  const time = new Intl.DateTimeFormat(locale, { dateStyle: 'medium', timeStyle: 'short' });

  onMount(() => void load());

  async function load(before?: string) {
    if (fetching) return;
    fetching = true;
    try {
      const { changes, next: more } = await deeds({ files, before });
      known = before ? [...(known ?? []), ...changes] : changes;
      next = more;
      problem = undefined;
    } catch {
      problem = { text: t.common.loadProblem };
    } finally {
      fetching = false;
    }
  }

  async function undo({ id, about }: Deed) {
    busy = id;
    problem = undefined;
    try {
      const { refused, refused_total, pending } = await takeBack(id);
      const reasons = refused.map(({ reason }) => reason);
      // Other folders can take a while. Photos are in their new place in the lists already.
      const soon = about === 'setting' && pending;
      left = { ...left, [id]: soon ? t.programs.undoneSoon : refused_total ? refusalWords(reasons, refused_total) : '' };
      // Photos on their way to the trash or back can follow later.
      if (!reasons.includes('busy')) known = known?.map((deed) => (deed.id === id ? { ...deed, undo: soon ? 'impossible' : 'done' } : deed));
    } catch (error) {
      problem = { id, text: files ? folderProblem(error) : error instanceof APIError && error.status === 409 ? t.programs.notUndone : t.done.problem };
    } finally {
      busy = '';
    }
  }
</script>

<section class="settings-card" aria-labelledby="deeds">
  <h2 id="deeds" class={{ 'sr-only': files }}>{files ? t.files.history : t.programs.history}</h2>
  {#if known && !known.length}<p class="settings-note">{files ? t.files.nothing : t.programs.nothing}</p>{/if}
  {#if known?.length}
    <ul>
      {#each known as deed (deed.id)}
        <li>
          <p>
            <b>{sentence(deed)}</b>
            <span>{deed.program ? t.programs.by(deed.program.name, time.format(new Date(deed.at))) : time.format(new Date(deed.at))}</span>
          </p>
          {#if deed.undo === 'possible'}
            <button class="secondary-action" type="button" disabled={busy !== ''} aria-label="{t.common.undo}: {sentence(deed)}" onclick={() => undo(deed)}>{t.common.undo}</button>
          {:else if deed.undo === 'done'}<span class="undone">{t.programs.undone}</span>{/if}
          {#if deed.sample.length}
            <div>
              {#each deed.sample as photo (photo.id)}<a href="/photo/{photo.id}"><Picture {photo} width={64} alt={photo.name} /></a>{/each}
            </div>
          {/if}
          {#if left[deed.id]}<p class="form-message" role="status">{left[deed.id]}</p>{/if}
          {#if problem?.id === deed.id}<p class="form-message error" role="alert">{problem.text}</p>{/if}
        </li>
      {/each}
    </ul>
  {/if}
  {#if problem && !problem.id}<p class="form-message error" role="alert">{problem.text}</p>{/if}
  {#if next}<div class="actions"><button class="secondary-action" type="button" disabled={fetching} onclick={() => load(next)}>{t.programs.more}</button></div>{/if}
</section>

<style>
  ul {
    display: grid;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  li {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto;
    align-items: start;
    padding: 16px 0;
    gap: 10px 16px;
    border-top: 1px solid var(--line);
  }

  li:first-child {
    border-top: 0;
    padding-top: 0;
  }

  li > div,
  .form-message {
    grid-column: 1 / -1;
  }

  li > div {
    display: flex;
    gap: 6px;
  }

  p span {
    display: block;
  }

  p span,
  .undone {
    color: var(--quiet);
  }

  .undone {
    padding: 8px 0;
  }

  a {
    width: 64px;
    height: 64px;
    overflow: hidden;
    border-radius: 6px;
  }
</style>
