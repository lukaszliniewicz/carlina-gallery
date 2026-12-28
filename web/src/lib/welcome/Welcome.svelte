<!-- The page around everything that comes before the photos: signing in and setting up. -->
<script lang="ts">
  import type { Snippet } from 'svelte';
  import Thistle from '../ui/Thistle.svelte';

  let { title, children }: { title: string; children?: Snippet } = $props();
</script>

<svelte:head><title>{title}</title></svelte:head>

<main>
  <div class="column">
    <Thistle />
    <h1>{title}</h1>
    {@render children?.()}
  </div>
  <div class="large" aria-hidden="true"><Thistle /></div>
</main>

<style>
  main {
    position: relative;
    display: grid;
    min-height: 100dvh;
    padding: 32px max(24px, 9vw) 48px;
    align-items: center;
    overflow: hidden;
  }

  .column {
    position: relative;
    z-index: 1;
    display: grid;
    width: min(360px, 100%);
    gap: 18px;
  }

  h1 {
    margin-top: 10px;
    font-size: 34px;
  }

  .column > :global(svg) {
    width: 56px;
    height: 56px;
  }

  /* On a narrower page it moves to the right, so that its rays end beside the column. */
  .large {
    position: absolute;
    left: max(100vw - 106vmin, 9vw + 330px);
    bottom: -30vmin;
  }

  .large > :global(svg) {
    width: 130vmin;
    height: 130vmin;
    color: var(--thistle-soft);
  }

  @media (max-width: 700px) {
    main {
      align-items: start;
      padding-top: 9vh;
    }

    .large {
      right: -46vmin;
      left: auto;
      bottom: -62vmin;
    }
  }
</style>
