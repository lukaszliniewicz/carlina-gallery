<!-- Above the photos while many more are on their way. -->
<script lang="ts">
  import { session } from '../session.svelte';
  import { t } from '../text';
  import type { Arrivals } from './arrivals.svelte';
  import { roughly } from './duration';

  let { arrivals }: { arrivals: Arrivals } = $props();

  const time = $derived(arrivals.minutes === undefined || arrivals.looking ? undefined : roughly(arrivals.minutes));
</script>

<div class="arriving">
  <p>
    {#if arrivals.waiting}{t.arrivals.waiting(arrivals.waiting)}{/if}
    {#if arrivals.looking}{t.arrivals.looking}{:else if time}{t.arrivals.time(time)}{/if}
    {#if session.mayAddFolders()}<a href="/settings/folders">{t.arrivals.folders}</a>{/if}
  </p>
  {#if arrivals.waiting && !arrivals.looking}<progress value={arrivals.photos} max={arrivals.photos + arrivals.waiting} aria-label={t.arrivals.progress}></progress>{/if}
</div>

<style>
  .arriving {
    display: grid;
    max-width: 70ch;
    padding: 4px 8px 16px;
    gap: 8px;
  }

  p {
    color: var(--quiet);
  }

  progress {
    width: min(340px, 100%);
    height: 6px;
    accent-color: var(--thistle);
  }

  @media (max-width: 700px) {
    .arriving {
      padding-inline: 12px;
    }
  }
</style>
