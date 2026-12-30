<!-- Asks whether two of them are the same person. -->
<script lang="ts">
  import { t } from '../text';
  import type { Doubt, Group } from './api';
  import FacePicture from './FacePicture.svelte';

  let { doubt, busy, onanswer, onlater }: { doubt: Doubt; busy: boolean; onanswer: (same: boolean) => void; onlater: () => void } = $props();
</script>

{#snippet side({ id, name, sample, photos }: Group)}
  <a href="/people/{id}">
    <span class="faces">{#each sample.slice(0, 4) as face (face.id)}<span><FacePicture {face} /></span>{/each}</span>
    <span class="who">{name || t.people.unnamed}<small>{t.photos.count(photos)}</small></span>
  </a>
{/snippet}

<section aria-labelledby="doubt">
  <h2 id="doubt">{t.people.same}</h2>
  {#if doubt.reason}<p>{t.people.asked(doubt.reason)}</p>{/if}
  <div class="sides">{@render side(doubt.one)}{@render side(doubt.other)}</div>
  <div class="actions">
    <button class="primary-action" type="button" disabled={busy} onclick={() => onanswer(true)}>{t.people.yes}</button>
    <button class="answer" type="button" disabled={busy} onclick={() => onanswer(false)}>{t.people.no}</button>
    <button class="quiet-action" type="button" disabled={busy} onclick={onlater}>{t.people.later}</button>
  </div>
</section>

<style>
  section {
    display: grid;
    max-width: 640px;
    margin-bottom: 36px;
    padding: 20px;
    gap: 16px;
    border-radius: 12px;
    background: var(--panel);
  }

  p {
    color: var(--quiet);
    overflow-wrap: anywhere;
  }

  .sides {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 20px;
  }

  a {
    text-decoration: none;
  }

  a:hover .who {
    text-decoration: underline;
    text-underline-offset: 3px;
  }

  .faces {
    display: grid;
    grid-template-columns: repeat(4, minmax(0, 1fr));
    gap: 4px;
  }

  .faces > span {
    aspect-ratio: 1;
    overflow: hidden;
    border-radius: 6px;
  }

  .who {
    display: block;
    margin-top: 8px;
    font-weight: 600;
    overflow-wrap: anywhere;
  }

  small {
    display: block;
    color: var(--quiet);
    font-weight: 400;
  }

  .answer {
    min-height: 44px;
    padding: 6px 16px;
    border-radius: 8px;
    background: var(--press);
  }

  .answer:hover {
    background: var(--line);
  }

  @media (max-width: 700px) {
    .faces {
      grid-template-columns: 1fr 1fr;
    }
  }
</style>
