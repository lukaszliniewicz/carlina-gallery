<!-- Above the photos of a new gallery: one more thing that it can do. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { t } from '../text';
  import { NextStep } from './steps.svelte';

  const next = new NextStep();
  onMount(() => void next.find());
</script>

{#if next.step}
  {@const { title, help, go } = t.steps[next.step]}
  <section aria-labelledby="next-step">
    <h2 id="next-step">{title}</h2>
    <p>{help}</p>
    <div class="actions">
      <a class="secondary-action" href={next.to}>{go}</a>
      <button class="quiet-action" type="button" onclick={() => next.notNow()}>{t.steps.notNow}</button>
    </div>
  </section>
{/if}

<style>
  section {
    display: grid;
    max-width: 640px;
    margin: 4px 8px 24px;
    padding: 18px 20px;
    gap: 8px;
    border-radius: 10px;
    box-shadow: inset 0 0 0 1px var(--line);
  }

  h2 {
    font-size: 17px;
  }

  p {
    max-width: 62ch;
    color: var(--quiet);
  }

  .actions {
    margin-top: 6px;
  }

  @media (max-width: 700px) {
    section {
      margin-inline: 12px;
    }
  }
</style>
