<!-- All that the gallery is doing with the photos, and how far it is. Each part leads to the page with its settings. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { roughly } from '../arrivals/duration';
  import type { AuthenticatedSession, PublicConfig } from '../auth';
  import { locale, t } from '../text';
  import { Works } from './works.svelte';

  let { auth, config }: { auth: AuthenticatedSession; config: PublicConfig } = $props();

  const id = $props.id();
  // Whoever signs in as somebody else gets a new page.
  // svelte-ignore state_referenced_locally
  const works = new Works(auth, config);
  onMount(() => works.follow());

  const number = (count: number) => count.toLocaleString(locale);
</script>

<div class="settings-view">
  <p class="help">{t.progress.help}</p>
  {#if works.problem}<p class="form-message error" role="alert">{t.common.tryingAgain}</p>{/if}
  {#if works.known && !works.all.length}<p>{t.progress.none}</p>{/if}
  <ul>
    {#each works.all as { key, title, note, to, done, all, minutes, says, stopped, failed } (key)}
      {@const time = minutes === undefined ? undefined : roughly(minutes)}
      <li>
        <h2 id="{id}-{key}"><a href={to}>{title}</a></h2>
        {#if note}<p class="note">{note}</p>{/if}
        {#if done < all}
          <progress class={{ still: stopped }} value={done} max={all} aria-labelledby="{id}-{key}"></progress>
          <p class="numbers"><span>{t.progress.of(number(done), number(all))}</span>{#if time}<span>{t.progress.left(time)}</span>{/if}</p>
        {/if}
        {#if stopped}<p class="stopped">{stopped}</p>{/if}
        {#if says}<p>{says}</p>{/if}
        {#if failed}<p class="note">{failed}</p>{/if}
      </li>
    {/each}
  </ul>
</div>

<style>
  .help {
    max-width: 62ch;
  }

  ul {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  li {
    display: grid;
    padding: 20px 0;
    gap: 6px;
    border-top: 1px solid var(--line);
  }

  h2 {
    font-size: 18px;
  }

  h2 a {
    text-decoration: none;
  }

  h2 a:hover {
    text-decoration: underline;
    text-underline-offset: 3px;
  }

  .note {
    color: var(--quiet);
    font-size: 15px;
  }

  progress {
    width: 100%;
    height: 8px;
    margin-top: 8px;
    accent-color: var(--thistle);
  }

  .still {
    accent-color: var(--quiet);
  }

  .numbers {
    display: flex;
    flex-wrap: wrap;
    justify-content: space-between;
    gap: 2px 16px;
    font-variant-numeric: tabular-nums;
  }

  .stopped {
    color: var(--bad);
  }
</style>
