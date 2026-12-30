<!-- What the photos on the page have in common. Each label can be taken away. -->
<script lang="ts">
  import { page } from '$app/state';
  import { SvelteSet } from 'svelte/reactivity';
  import { keepTrying } from '../keep-trying';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import { addressOf, groupsOf, icons, learnNames, nameOf, type Condition } from './labels';

  let { conditions, onall, onkeep }: {
    conditions: Condition[];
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

  const without = (condition: Condition) => addressOf(page.url.pathname, conditions.filter((other) => other !== condition), page.url.searchParams.get('for'));
</script>

<div class="labels">
  {#each labels as { condition, name, missing, or } (String(condition))}
    {@const text = name ?? (missing ? t.search.gone : '…')}
    {#if or}<small>{t.search.or}</small>{/if}
    <a href={without(condition)} aria-label={t.search.remove(text)}><Icon name={icons[condition[0]]} /><span>{text}</span><Icon name="close" /></a>
  {/each}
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
