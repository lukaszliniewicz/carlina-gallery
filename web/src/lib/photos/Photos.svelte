<!-- A page with a timeline: all photos, or those that belong to a question. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { onMount, tick, untrack } from 'svelte';
  import Bar from '../frame/Bar.svelte';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Viewer from '../viewer/Viewer.svelte';
  import type { Photo, Question } from './api';
  import { monthName } from './dates';
  import { PhotoList } from './list.svelte';
  import Timeline from './Timeline.svelte';

  let { question = {}, within = '', title, none = t.photos.none, noneHelp = t.photos.noneHelp }: {
    question?: Question;
    /** The same question in the address of an opened photo, so that its arrows lead through these photos. */
    within?: string;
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

  let timeline = $state<ReturnType<typeof Timeline>>();
  const hrefOf = ({ id }: Photo) => `/photo/${id}${within}`;
  // An opened photo has an address of its own, but this page stays where it is underneath.
  const opened = $derived(page.shallow?.url.pathname.startsWith('/photo/') ? page.shallow.params?.id : undefined);

  function open(photo: Photo, replace = false) {
    void goto(hrefOf(photo), { shallow: true, replace });
  }

  // The viewer may have been closed with the browser's own way back, so this does not wait for its button.
  let seen = $state<string>();
  $effect(() => {
    if (opened || !seen) return;
    const last = seen;
    seen = undefined;
    void tick().then(() => timeline?.reveal(last));
  });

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
    <Timeline bind:this={timeline} {list} {hrefOf} onopen={open} bind:month />
  {/if}
</main>
{#if opened}<Viewer {list} id={opened} bind:shown={seen} onstay={(photo) => open(photo, true)} onclose={() => history.back()} />{/if}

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
