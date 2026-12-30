<script lang="ts">
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import Icon from '../ui/Icon.svelte';
  import { alike } from '../people/doing';
  import { act } from './actions';
  import type { Asked } from './Asking.svelte';
  import { suggestions, summaryOf, type Change, type Common, type Suggestion } from './changes';

  let { list, target, count, onclose }: Asked = $props();

  let present = $state.raw<Common[]>([]);
  let removed = $state.raw<string[]>([]);
  /** IDs of tags, or names of new ones, with what the button says. */
  let added = $state.raw<{ value: string; name: string }[]>([]);
  let text = $state('');
  let found = $state.raw<Suggestion[]>([]);
  let busy = $state(false);
  let problem = $state(false);

  const name = $derived(text.trim());
  /** What some of the photos do not have yet. */
  const others = $derived(found.filter(({ label }) => !added.some((tag) => alike(tag.name, label))
    && !present.some((tag) => tag.photos === count && alike(tag.name, label))));
  const mayMake = session.current?.memberships.some(({ role }) => role === 'owner' || role === 'manager');
  const isNew = $derived(name && !found.some(({ label }) => alike(label, name)) && !added.some((tag) => alike(tag.name, name)));

  $effect(() => {
    const under = new AbortController();
    summaryOf(target.which(), under.signal).then(({ tags }) => (present = tags), () => (problem = !under.signal.aborted));
    return () => under.abort();
  });

  $effect(() => {
    const wanted = name;
    const under = new AbortController();
    const soon = setTimeout(async () => {
      try {
        found = await suggestions(wanted, { kind: 'any-tag' }, under.signal);
      } catch {
        if (!under.signal.aborted) found = [];
      }
    }, wanted ? 150 : 0);
    return () => {
      clearTimeout(soon);
      under.abort();
    };
  });

  function add(tag: { value: string; name: string }) {
    added = [...added, tag];
    text = '';
  }

  const known = ({ condition, label }: Suggestion) => ({ value: String(condition.tag), name: label });

  function enter(event: SubmitEvent) {
    event.preventDefault();
    if (!name) return void save();
    const same = others.find(({ label }) => alike(label, name));
    if (same) add(known(same));
    else if (isNew && mayMake) add({ value: name, name });
  }

  async function save() {
    if (busy) return;
    const changes: Change[] = [
      ...(added.length ? [{ add_tags: added.map(({ value }) => value) }] : []),
      ...(removed.length ? [{ remove_tags: removed }] : [])
    ];
    if (!changes.length) return onclose(false);
    busy = true;
    // Some photos can have got a tag, and others lost one. Nobody knows how many that are together.
    if (await act(list, target, changes, changes.length > 1 ? () => t.done.severalTags : t.done.tags)) onclose(true);
    busy = false;
  }
</script>

<Dialog title={t.tagDialog.title(t.photos.count(count))} onclose={() => onclose(false)}>
  {#if added.length}
    <div class="tags">
      {#each added as tag (tag.value)}
        <button class="chosen" type="button" aria-label={t.tagDialog.remove(tag.name)} onclick={() => (added = added.filter((other) => other !== tag))}>
          {tag.name}<Icon name="close" />
        </button>
      {/each}
    </div>
  {/if}
  <form class="field" onsubmit={enter}>
    <label for="tag">{t.tagDialog.add}</label>
    <input id="tag" bind:value={text} maxlength="100" autocomplete="off" enterkeyhint="done" />
  </form>
  <div class="tags">
    {#if isNew && mayMake}<button type="button" onclick={() => add({ value: name, name })}>{t.tagDialog.create(name)}</button>{/if}
    {#each others as tag (tag.condition.tag)}<button type="button" onclick={() => add(known(tag))}>{tag.label}</button>{/each}
  </div>
  {#if isNew && !mayMake}<p class="hint">{t.tagDialog.unknown}</p>{/if}
  {#if present.length}
    <h3>{t.tagDialog.present}</h3>
    <div class="tags">
      {#each present as { id, name: tag, photos } (id)}
        {@const gone = removed.includes(id)}
        <button
          class={{ gone }} type="button" aria-label={gone ? t.tagDialog.keep(tag) : t.tagDialog.remove(tag)}
          onclick={() => (removed = gone ? removed.filter((other) => other !== id) : [...removed, id])}
        ><span>{tag}</span>{#if count > 1}<small>{photos}</small>{/if}<Icon name={gone ? 'restore' : 'close'} /></button>
      {/each}
    </div>
  {/if}
  {#if problem}<p class="form-message error" role="alert">{t.common.loadProblem}</p>{/if}
  <div class="actions">
    <button class="primary-action" type="button" disabled={busy || !(added.length || removed.length)} onclick={save}>{t.common.save}</button>
    <button class="secondary-action" type="button" onclick={() => onclose(false)}>{t.common.cancel}</button>
  </div>
</Dialog>

<style>
  .tags {
    display: flex;
    flex-wrap: wrap;
    margin: 12px 0;
    gap: 8px;
  }

  .tags button {
    display: inline-flex;
    align-items: center;
    min-height: 40px;
    padding: 0 14px;
    gap: 8px;
    border-radius: 20px;
    background: var(--panel);
    overflow-wrap: anywhere;
    text-align: start;
  }

  .tags button:hover {
    background: var(--press);
  }

  .tags .chosen {
    color: var(--thistle);
    background: var(--thistle-soft);
    font-weight: 600;
  }

  .tags :global(svg) {
    width: 16px;
    height: 16px;
  }

  .gone span {
    color: var(--quiet);
    text-decoration: line-through;
  }

  small {
    color: var(--quiet);
  }

  h3 {
    margin-top: 20px;
  }
</style>
