<!-- The tags of a library: a tree, in which one tag can be changed at a time. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession, Membership } from '../auth';
  import { getTaxonomy, TaxonomyTagError, updateTaxonomy, type TaxonomyCommand, type TaxonomyNode, type TaxonomyStatus } from '../taxonomy-tags';
  import { locale, t } from '../text';

  let { auth, membership }: { auth: AuthenticatedSession; membership: Membership } = $props();

  let status = $state.raw<TaxonomyStatus>();
  /** The tag whose form is open, and what is in the form. */
  let changing = $state('');
  let name = $state('');
  let parent = $state('');
  let below = $state('');
  let busy = $state(false);
  let message = $state('');
  let problem = $state('');

  const id = $props.id();
  const moment = (time: string) => new Date(time).toLocaleString(locale, { dateStyle: 'long', timeStyle: 'short' });
  const children = $derived(Map.groupBy(
    (status?.nodes ?? []).toSorted((a, b) => a.label.localeCompare(b.label)),
    (tag) => tag.parent_id ?? ''
  ));
  const open = $derived(status?.nodes.find((tag) => tag.id === changing));

  onMount(load);

  async function load() {
    try {
      status = await getTaxonomy(membership.library_id);
    } catch {
      problem = t.common.loadProblem;
    }
  }

  function change(tag: TaxonomyNode) {
    changing = changing === tag.id ? '' : tag.id;
    name = tag.label;
    parent = tag.parent_id ?? '';
    below = '';
    message = '';
    problem = '';
  }

  /** Every tag that this one can belong to, with the names above it. */
  function parents(tag: TaxonomyNode) {
    const found: { id: string; path: string }[] = [];
    const walk = (above: string, path: string) => {
      for (const next of children.get(above) ?? []) {
        if (next.id === tag.id) continue;
        const here = path ? `${path} / ${next.label}` : next.label;
        if (!next.deprecated && next.cardinality === tag.cardinality) found.push({ id: next.id, path: here });
        walk(next.id, here);
      }
    };
    walk('', '');
    return found;
  }

  /** A command without the version of the tags that it is meant for. */
  type Step = TaxonomyCommand extends infer Command ? (Command extends unknown ? Omit<Command, 'expected_generation'> : never) : never;

  async function apply(...steps: Step[]) {
    if (!status || busy) return false;
    busy = true;
    message = '';
    problem = '';
    try {
      for (const step of steps) {
        status = await updateTaxonomy(membership.library_id, { ...step, expected_generation: status.generation } as TaxonomyCommand, auth.csrf_token);
      }
      message = t.tags.saved;
      return true;
    } catch (error) {
      problem = error instanceof TaxonomyTagError && error.status === 409 ? t.tags.changedElsewhere : t.tags.problem;
      await load();
      return false;
    } finally {
      busy = false;
    }
  }

  async function save(event: SubmitEvent, tag: TaxonomyNode) {
    event.preventDefault();
    const steps: Step[] = [];
    if (name.trim() !== tag.label) steps.push({ operation: 'rename', node_id: tag.id, label: name.trim() });
    if (parent !== (tag.parent_id ?? '')) steps.push({ operation: 'move', node_id: tag.id, parent_node_id: parent });
    if (await apply(...steps)) changing = '';
  }

  async function add(event: SubmitEvent, tag: TaxonomyNode) {
    event.preventDefault();
    if (await apply({ operation: 'create', parent_node_id: tag.id, label: below.trim() })) below = '';
  }
</script>

{#snippet branch(above: string)}
  <ul>
    {#each children.get(above) ?? [] as tag (tag.id)}
      <li>
        <button class={['tag', { retired: tag.deprecated }]} type="button" aria-expanded={changing === tag.id} onclick={() => change(tag)}>
          {tag.label}{#if tag.deprecated}<span>{t.tags.retired}</span>{/if}
        </button>
        {#if open === tag}
          <div class="form">
            {#if tag.parent_id}
              <form onsubmit={(event) => save(event, tag)}>
                <div class="field"><label for="{id}-name">{t.tags.name}</label><input id="{id}-name" bind:value={name} required maxlength="160" autocomplete="off" /></div>
                <div class="field">
                  <label for="{id}-parent">{t.tags.parent}</label>
                  <select id="{id}-parent" bind:value={parent}>
                    {#each parents(tag) as entry (entry.id)}<option value={entry.id}>{entry.path}</option>{/each}
                  </select>
                </div>
                <div class="actions">
                  <button class="primary-action" type="submit" disabled={busy || (name.trim() === tag.label && parent === tag.parent_id)}>{t.tags.save}</button>
                  <button
                    class="secondary-action" type="button" disabled={busy}
                    onclick={() => apply({ operation: tag.deprecated ? 'reactivate' : 'deprecate', node_id: tag.id })}
                  >{tag.deprecated ? t.tags.offerAgain : t.tags.retire}</button>
                </div>
              </form>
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
        <summary>{t.tags.earlier}</summary>
        <ol>
          {#each status.history.slice(1) as version (version.version_id)}
            <li>
              <span>{moment(version.created_at)}, {version.created_by}</span>
              <button class="text-action" type="button" disabled={busy} onclick={() => apply({ operation: 'restore', restore_version_id: version.version_id })}>{t.tags.goBack}</button>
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

  .add {
    display: flex;
    flex-wrap: wrap;
    align-items: end;
    gap: 10px;
  }

  .add .field {
    flex: 1 1 200px;
  }

  summary {
    display: flex;
    align-items: center;
    min-height: 44px;
    font-weight: 600;
    cursor: pointer;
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
