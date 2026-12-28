<!-- A page with a timeline: all photos, or those that belong to a question. -->
<script lang="ts">
  import { onMount, untrack } from 'svelte';
  import Bar from '../frame/Bar.svelte';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import type { Question } from './api';
  import { monthName } from './dates';
  import { PhotoList } from './list.svelte';
  import Timeline from './Timeline.svelte';

  let { question = {}, title, none = t.photos.none, noneHelp = t.photos.noneHelp }: {
    question?: Question;
    /** Without a title, the bar shows the month that is on the screen. */
    title?: string;
    none?: string;
    noneHelp?: string;
  } = $props();

  // Another question is another page, so the list is made once.
  const list = untrack(() => new PhotoList(question));
  let month = $state<string>();
  const empty = $derived(list.months?.length === 0);
  const mayAdd = $derived(!question.selection && session.config?.source_management_enabled
    && session.current?.memberships.some(({ role }) => role !== 'viewer'));

  onMount(() => {
    void list.refresh();
    return () => list.close();
  });

  // New photos appear by themselves, sooner while there are none at all.
  $effect(() => {
    const again = setInterval(() => {
      if (document.visibilityState === 'visible') void list.refresh();
    }, empty || list.problem ? 10_000 : 60_000);
    return () => clearInterval(again);
  });
</script>

<Bar title={title ?? (month ? monthName(month) : t.pages.photos)} />
<main>
  {#if list.problem}<p class="form-message error problem" role="alert">{t.photos.problem}</p>{/if}
  {#if empty}
    <div class="none">
      <h2>{none}</h2>
      <p>{noneHelp}</p>
      {#if mayAdd}<a class="primary-action" href="/settings/folders">{t.photos.addFolder}</a>{/if}
    </div>
  {:else}
    <Timeline {list} bind:month />
  {/if}
</main>

<style>
  .problem {
    margin: 8px 72px 8px 8px;
  }

  .none {
    display: grid;
    max-width: 46ch;
    padding: 14vh 8px 0;
    gap: 12px;
    justify-items: start;
  }

  .none p {
    margin-bottom: 8px;
    color: var(--quiet);
  }

  @media (max-width: 700px) {
    .problem {
      margin: 8px 12px;
    }

    .none {
      padding-inline: 12px;
    }
  }
</style>
