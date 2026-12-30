<!-- The photos with one person. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import Back from '../frame/Back.svelte';
  import Bar from '../frame/Bar.svelte';
  import Photos from '../photos/Photos.svelte';
  import { questionIn } from '../photos/question';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import Alikes from './Alikes.svelte';
  import { personOf, type Group } from './api';
  import { keepUp } from './doing';
  import FacePicture from './FacePicture.svelte';
  import PersonForm from './PersonForm.svelte';

  let { id }: { id: string } = $props();

  let person = $state.raw<Group>();
  let failed = $state<'gone' | 'problem'>();
  let editing = $state(false);
  /** Somebody looks for others who are the same person. */
  let looking = $state(false);

  $effect(() => keepUp((signal) => personOf(id, signal), (found) => {
    person = found;
    failed = undefined;
  }, (why) => (failed = why)));

  const within = $derived(`?person=${id}`);
  const may = $derived(person && session.mayChange(person.library));
</script>

{#snippet back()}<Back href="/people" label={t.people.back} />{/snippet}
{#snippet end()}
  {#if may}<button class="quiet-action" type="button" aria-label={t.people.edit} title={t.people.edit} onclick={() => (editing = true)}><Icon name="pencil" /></button>{/if}
{/snippet}

{#snippet about()}
  {#if person}
    {#if failed === 'problem'}<p class="form-message error" role="alert">{t.common.tryingAgain}</p>{/if}
    <div class="about">
      <span class="face"><FacePicture face={person.cover} /></span>
      <p>{t.photos.count(person.photos)}{#if person.hidden}<br />{t.people.isHidden}{/if}</p>
      {#if may && !person.name}<button class="secondary-action" type="button" onclick={() => (editing = true)}>{t.people.who}</button>
      {:else if may && person.unsure}<a class="secondary-action" href="/people/{id}/faces">{t.people.check(person.unsure)}</a>{/if}
      {#if may}<button class="quiet-action" type="button" onclick={() => (looking = true)}>{person.name ? t.people.findMore(person.name) : t.people.findMoreOf}</button>{/if}
    </div>
  {/if}
{/snippet}

{#if person}
  <Photos
    question={questionIn(within)} {within} {person} title={person.name || t.people.unnamed} above={about} before={back} {end}
    none={t.people.noPhotos} noneHelp={t.people.noPhotosHelp}
  />
  {#if editing}<PersonForm {person} onjoin={(other) => void goto(`/people/${other.id}`, { replaceState: true })} onclose={() => (editing = false)} />{/if}
  {#if looking}
    <Alikes {person} onclose={(stays) => {
      looking = false;
      if (stays && stays.id !== id) void goto(`/people/${stays.id}`, { replaceState: true });
    }} />
  {/if}
{:else}
  <Bar title={t.pages.people} before={back} />
  {#if failed === 'gone'}<main><h2>{t.people.gone}</h2><p>{t.people.goneHelp}</p></main>
  {:else if failed}<main><p role="alert">{t.common.tryingAgain}</p></main>{/if}
{/if}

<style>
  main {
    display: grid;
    max-width: 46ch;
    padding: 14vh 12px 0;
    gap: 12px;
  }

  p {
    color: var(--quiet);
  }

  .about {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    padding: 0 8px 16px;
    gap: 12px 16px;
  }

  .face {
    width: 72px;
    height: 72px;
    overflow: hidden;
    border-radius: 50%;
  }

  @media (max-width: 700px) {
    .about {
      padding-inline: 12px;
    }
  }
</style>
