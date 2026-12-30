<!-- The tags of a library: a tree, in which one tag can be changed at a time. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { APIError, type AuthenticatedSession, type Membership } from '../auth';
  import { locale, t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import { changeTags, tagsOf, type Step, type Tag, type Tags } from './taxonomy';

  let { auth, membership }: { auth: AuthenticatedSession; membership: Membership } = $props();

  let status = $state.raw<Tags>();
  /** The tag whose form is open, and what is in the form. */
  let changing = $state('');
  let name = $state('');
  let parent = $state('');
  let below = $state('');
  let meaning = $state('');
  /** The tag has its new name, but could not go to where it is shown yet. */
  let stuck = $state(false);
  /** The tag that this one becomes a part of */
  let into = $state('');
  let busy = $state(false);
  let message = $state('');
  let problem = $state('');

  const id = $props.id();
  const moment = (time: string) => new Date(time).toLocaleString(locale, { dateStyle: 'long', timeStyle: 'short' });
  const sorted = $derived((status?.nodes ?? []).toSorted((a, b) => a.label.localeCompare(b.label)));
  const byID = $derived(new Map(sorted.map((tag) => [tag.id, tag])));
  const children = $derived(Map.groupBy(sorted.filter(({ merged }) => !merged), place));
  /** The tags that are a part of another one, by the ID of that one */
  const parts = $derived(Map.groupBy(sorted.filter(({ merged }) => merged), (tag) => tag.parent_id ?? ''));
  const open = $derived(status?.nodes.find((tag) => tag.id === changing));

  onMount(load);

  /** The tag below which this one is shown. A hidden one can still belong to a tag that has become a part of another. */
  function place(tag: Tag) {
    let above = byID.get(tag.parent_id ?? '');
    while (above?.merged) above = byID.get(above.parent_id ?? '');
    return above?.id ?? '';
  }

  async function load() {
    try {
      status = await tagsOf(membership.library_id);
    } catch {
      problem = t.common.loadProblem;
    }
  }

  /** Brings the open form up to date, except for what the person has changed in it. */
  async function reload() {
    const before = open;
    const was = before && place(before);
    await load();
    if (!before || changing !== before.id || !open) return;
    if (name === before.label) name = open.label;
    if (parent === was) parent = place(open);
    if (meaning === (before.description ?? '')) meaning = open.description ?? '';
  }

  function change(tag: Tag) {
    changing = changing === tag.id ? '' : tag.id;
    name = tag.label;
    parent = place(tag);
    meaning = tag.description ?? '';
    stuck = false;
    into = '';
    below = '';
    message = '';
    problem = '';
  }

  /** Every tag that this one can belong to or become a part of, with the names above it. */
  function others(tag: Tag) {
    const found: { id: string; label: string; path: string; group: boolean }[] = [];
    const walk = (above: string, path: string) => {
      for (const next of children.get(above) ?? []) {
        if (next.id === tag.id) continue;
        const here = path ? `${path} / ${next.label}` : next.label;
        if (!next.deprecated && next.cardinality === tag.cardinality) found.push({ id: next.id, label: next.label, path: here, group: !next.parent_id });
        walk(next.id, here);
      }
    };
    walk('', '');
    return found;
  }

  async function apply(steps: Step[], done = t.tags.saved, refused = t.tags.problem) {
    if (!status || busy) return false;
    busy = true;
    message = '';
    problem = '';
    try {
      for (const step of steps) status = await changeTags(membership.library_id, status.generation, step);
      message = done;
      return true;
    } catch (error) {
      problem = error instanceof APIError && error.status === 409 ? t.tags.changedElsewhere : refused;
      await reload();
      return false;
    } finally {
      busy = false;
    }
  }

  async function save(event: SubmitEvent, tag: Tag) {
    event.preventDefault();
    const steps: Step[] = [];
    const wanted = name.trim();
    const renamed = wanted !== tag.label;
    // With another name, it can really go to where it is shown.
    const follows = (renamed || stuck) && parent !== (tag.parent_id ?? '');
    if (renamed) steps.push({ operation: 'rename', node_id: tag.id, label: wanted });
    if (parent !== place(tag) || follows) steps.push({ operation: 'move', node_id: tag.id, parent_node_id: parent });
    if (meaning.trim() !== (tag.description ?? '')) steps.push({ operation: 'describe', node_id: tag.id, description: meaning.trim() });
    const saved = await apply(steps);
    if (changing !== tag.id) return;
    if (saved) changing = '';
    else stuck = follows && open?.label === wanted;
  }

  async function join(event: SubmitEvent, tag: Tag) {
    event.preventDefault();
    const stays = status?.nodes.find(({ id }) => id === into);
    if (stays && await apply([{ operation: 'merge', node_id: tag.id, into_node_id: into }], t.tags.joined(tag.label, stays.label), t.tags.joinProblem) && changing === tag.id) changing = '';
  }

  async function add(event: SubmitEvent, tag: Tag) {
    event.preventDefault();
    if (await apply([{ operation: 'create', parent_node_id: tag.id, label: below.trim() }]) && changing === tag.id) below = '';
  }
</script>

{#snippet branch(above: string)}
  <ul>
    {#each children.get(above) ?? [] as tag (tag.id)}
      <li>
        <button class={['tag', { retired: tag.deprecated }]} type="button" aria-expanded={changing === tag.id} onclick={() => change(tag)}>
          {tag.label}
          {#if tag.deprecated}<span>{t.tags.retired}</span>
          {:else if parts.has(tag.id)}<span>{t.tags.with(parts.get(tag.id)!.map(({ label }) => label).join(', '))}</span>{/if}
        </button>
        {#if open === tag}
          {@const possible = others(tag)}
          <div class="form">
            {#if tag.parent_id}
              <form onsubmit={(event) => save(event, tag)}>
                <div class="field"><label for="{id}-name">{t.tags.name}</label><input id="{id}-name" bind:value={name} required maxlength="160" autocomplete="off" /></div>
                <div class="field">
                  <label for="{id}-parent">{t.tags.parent}</label>
                  <select id="{id}-parent" bind:value={parent}>
                    {#each possible as entry (entry.id)}<option value={entry.id}>{entry.path}</option>{/each}
                  </select>
                </div>
                <div class="field">
                  <label for="{id}-meaning">{t.tags.meaning}</label>
                  <input id="{id}-meaning" bind:value={meaning} maxlength="200" autocomplete="off" aria-describedby="{id}-meaning-help" />
                  <small id="{id}-meaning-help">{t.tags.meaningHelp}</small>
                </div>
                <div class="actions">
                  <button
                    class="primary-action" type="submit"
                    disabled={busy || (name.trim() === tag.label && parent === place(tag) && meaning.trim() === (tag.description ?? '') && !stuck)}
                  >{t.tags.save}</button>
                  <button
                    class="secondary-action" type="button" disabled={busy}
                    onclick={() => apply([{ operation: tag.deprecated ? 'reactivate' : 'deprecate', node_id: tag.id }])}
                  >{tag.deprecated ? t.tags.offerAgain : t.tags.retire}</button>
                </div>
              </form>
              {#if parts.has(tag.id)}
                <div role="group" aria-labelledby="{id}-parts">
                  <strong id="{id}-parts">{t.tags.parts}</strong>
                  <ul class="parts">
                    {#each parts.get(tag.id) ?? [] as part (part.id)}
                      <li>
                        <span>{part.label}</span>
                        <button
                          class="text-action" type="button" disabled={busy} aria-label={t.tags.separate(part.label)}
                          onclick={() => apply([{ operation: 'reactivate', node_id: part.id }], t.tags.separated(part.label), t.tags.separateProblem)}
                        >{t.tags.separateShort}</button>
                      </li>
                    {/each}
                  </ul>
                </div>
              {/if}
              {#if possible.some(({ group }) => !group)}
                <details>
                  <summary><Icon name="right" />{t.tags.join}</summary>
                  <form onsubmit={(event) => join(event, tag)}>
                    <div class="field">
                      <label for="{id}-into">{t.tags.into}</label>
                      <select id="{id}-into" bind:value={into} required>
                        <option value="">{t.tags.choose}</option>
                        {#each possible.filter(({ group }) => !group) as entry (entry.id)}<option value={entry.id}>{entry.path}</option>{/each}
                      </select>
                      {#each possible.filter((entry) => entry.id === into) as { label } (label)}
                        <small>{t.tags.joinHelp(tag.label, label)} {#if children.has(tag.id)}{t.tags.joinBelow(tag.label, label)}{/if}</small>
                      {/each}
                    </div>
                    <div class="actions"><button class="secondary-action" type="submit" disabled={busy || !into}>{t.tags.joinNow}</button></div>
                  </form>
                </details>
              {/if}
            {/if}
            {#if !tag.deprecated}
              <form class="add" onsubmit={(event) => add(event, tag)}>
                <div class="field"><label for="{id}-below">{t.tags.addBelow(tag.label)}</label><input id="{id}-below" bind:value={below} required maxlength="160" autocomplete="off" /></div>
                <button class="secondary-action" type="submit" disabled={busy}>{t.tags.add}</button>
              </form>
            {/if}
          </div>
        {/if}
        {#if children.has(tag.id)}{@render branch(tag.id)}{/if}
      </li>
    {/each}
  </ul>
{/snippet}

<section class="settings-card" aria-labelledby={auth.memberships.length > 1 ? `${id}-title` : undefined}>
  {#if auth.memberships.length > 1}<h2 id="{id}-title">{membership.library_name}</h2>{/if}
  <p>{t.tags.help}</p>
  {#if message}<p class="form-message success" role="status">{message}</p>{/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  {#if status}
    <div class="tree">{@render branch('')}</div>
    {#if status.history.length > 1}
      <details>
        <summary><Icon name="right" />{t.tags.earlier}</summary>
        <ol>
          {#each status.history.slice(1) as version (version.version_id)}
            <li>
              <span>{moment(version.created_at)}, {version.created_by}</span>
              <button class="text-action" type="button" disabled={busy} onclick={() => apply([{ operation: 'restore', restore_version_id: version.version_id }])}>{t.tags.goBack}</button>
            </li>
          {/each}
        </ol>
      </details>
    {/if}
  {:else if !problem}
    <p role="status">{t.common.loading}</p>
  {/if}
</section>

<style>
  /* The tag that was changed can be far down. */
  .form-message {
    position: sticky;
    top: calc(var(--bar) + 4px);
    z-index: 1;
    box-shadow: 0 0 0 8px var(--ground);
  }

  ul,
  ol {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  ul ul {
    margin-left: 12px;
    padding-left: 10px;
    border-left: 1px solid var(--line);
  }

  .tree > ul > li > .tag {
    font: 600 18px/1.2 var(--title);
  }

  .tree > ul > li + li {
    margin-top: 12px;
  }

  .tag {
    display: flex;
    align-items: center;
    width: 100%;
    min-height: 44px;
    padding: 0 12px;
    gap: 10px;
    border-radius: 8px;
    text-align: start;
  }

  .tag:hover,
  .tag[aria-expanded='true'] {
    background: var(--panel);
  }

  .retired,
  .tag span {
    color: var(--quiet);
  }

  .tag span {
    font-size: 15px;
  }

  .form {
    display: grid;
    margin: 4px 0 14px;
    padding: 18px;
    gap: 22px;
    border-radius: 10px;
    background: var(--panel);
  }

  .form .secondary-action {
    background: var(--ground);
  }

  form {
    display: grid;
    gap: 16px;
  }

  .parts {
    margin: 0;
    padding: 0;
    border: 0;
  }

  .parts li {
    display: flex;
    align-items: center;
    justify-content: space-between;
    min-height: 44px;
    gap: 16px;
  }

  .add {
    display: flex;
    flex-wrap: wrap;
    align-items: end;
    gap: 10px;
  }

  .add .field {
    flex: 1 1 200px;
  }

  ol li {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    min-height: 44px;
    gap: 4px 16px;
  }
</style>
