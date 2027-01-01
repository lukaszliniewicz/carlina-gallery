<!-- What the photos on the page have in common. Each label can be taken away. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { SvelteSet } from 'svelte/reactivity';
  import { keepTrying } from '../keep-trying';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import { addressOf, groupsOf, icons, learnNames, nameOf, mannerIn, type Condition, type Order } from './labels';

  let { conditions, order, onall, onkeep }: {
    conditions: Condition[];
    /** The order of the photos, if somebody can choose another one. */
    order?: 'best' | Order;
    /** Chooses all these photos. */
    onall?: () => void;
    /** Makes an album of the conditions. */
    onkeep?: () => void;
  } = $props();

  // The names are the same for every page, so they are not part of this one. This only says when they have come.
  const asked = new SvelteSet<string>();
  const labels = $derived(groupsOf(conditions).flatMap((group) => group.map((condition, index) => ({
    condition, name: (asked.size, nameOf(condition)), missing: asked.has(String(condition)), or: index > 0
  }))));

  $effect(() => {
    const now = conditions;
    const answered = () => {
      for (const condition of now) asked.add(String(condition));
    };
    return keepTrying((signal) => learnNames(now, signal), answered, (why) => {
      if (why === 'gone') answered();
    });
  });

  const collecting = $derived(page.url.searchParams.get('for'));
  const manner = $derived(mannerIn(page.url.search));
  const without = (condition: Condition) => addressOf(page.url.pathname, conditions.filter((other) => other !== condition), collecting, manner);
  const inOrder = (wanted: string) => addressOf(page.url.pathname, conditions, collecting, { ...manner, order: wanted === 'best' ? undefined : (wanted as Order) });
</script>

<div class="labels">
  {#each labels as { condition, name, missing, or } (String(condition))}
    {@const text = name ?? (missing ? t.search.gone : '…')}
    {#if or}<small>{t.search.or}</small>{/if}
    <a href={without(condition)} aria-label={t.search.remove(text)}><Icon name={icons[condition[0]]} /><span>{text}</span><Icon name="close" /></a>
  {/each}
  {#if order}
    <div class="field">
      <select value={order} aria-label={t.search.order} onchange={({ currentTarget }) => void goto(inOrder(currentTarget.value), { reset: false })}>
        {#each ['best', 'newest', 'oldest'] as const as one (one)}<option value={one}>{t.search.orders[one]}</option>{/each}
      </select>
    </div>
  {/if}
  {#if onall}<button class="quiet-action" type="button" onclick={onall}>{t.search.all}</button>{/if}
  {#if onkeep}<button class="quiet-action" type="button" onclick={onkeep}>{t.search.keep}</button>{/if}
</div>

<style>
  .labels {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    padding: 4px 8px 14px;
    gap: 8px;
  }

  small {
    color: var(--quiet);
  }

  a {
    display: inline-flex;
    align-items: center;
    max-width: 100%;
    min-height: 44px;
    padding: 0 10px 0 14px;
    gap: 7px;
    border-radius: 22px;
    color: var(--thistle);
    background: var(--thistle-soft);
    font-weight: 600;
    text-decoration: none;
  }

  a:hover {
    background: var(--press);
  }

  .field select {
    width: auto;
    min-height: 44px;
  }

  span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .labels :global(svg) {
    width: 18px;
    height: 18px;
  }

  @media (max-width: 700px) {
    .labels {
      padding-inline: 12px;
    }
  }
</style>
