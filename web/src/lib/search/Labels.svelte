<!-- What the photos on the page have in common. Each label can be turned round and taken away. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { SvelteSet } from 'svelte/reactivity';
  import { keepTrying } from '../keep-trying';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import { addressOf, groupsOf, iconOf, learnNames, leavesOut, nameOf, mannerIn, turned, type Condition, type Order } from './labels';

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
    condition, name: nameOf(condition, asked.has(String(condition)) ? t.search.gone : undefined), missing: asked.has(String(condition)), or: index > 0, other: turned(condition)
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
  /** The page with another condition in the place of this one, or without it. */
  const instead = (condition: Condition, other?: Condition) =>
    addressOf(page.url.pathname, conditions.flatMap((one) => (one !== condition ? [one] : other ? [other] : [])), collecting, manner);
  const inOrder = (wanted: string) => addressOf(page.url.pathname, conditions, collecting, { ...manner, order: wanted === 'best' ? undefined : (wanted as Order) });
</script>

<div class="labels">
  {#each labels as { condition, name, missing, or, other } (String(condition))}
    {@const text = name ?? (missing ? t.search.gone : '…')}
    {#if or}<small>{t.search.or}</small>{/if}
    <div class="label" class:out={leavesOut(condition)}>
      {#if other && name}
        <a class="name" href={instead(condition, other)} title={leavesOut(condition) ? t.search.bringBack : t.search.leaveOut}><Icon name={iconOf(condition)} /><span>{text}</span></a>
      {:else}<div class="name"><Icon name={iconOf(condition)} /><span>{text}</span></div>{/if}
      <a class="away" href={instead(condition)} aria-label={t.search.remove(text)}><Icon name="close" /></a>
    </div>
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

  .label {
    display: inline-flex;
    max-width: 100%;
    min-height: 44px;
    border-radius: 22px;
    color: var(--thistle);
    background: var(--thistle-soft);
    font-weight: 600;
  }

  .out {
    color: inherit;
    background: var(--panel);
  }

  .name,
  .away {
    display: flex;
    align-items: center;
    min-width: 0;
    color: inherit;
    text-decoration: none;
  }

  .name {
    padding: 0 6px 0 14px;
    gap: 7px;
    border-radius: 22px 0 0 22px;
  }

  .away {
    flex: none;
    justify-content: center;
    width: 40px;
    border-radius: 0 22px 22px 0;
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
