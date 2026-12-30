<!-- Faces that the gallery has given to somebody by itself. Whoever looks at them says which ones are wrong. -->
<script lang="ts">
  import Back from '../frame/Back.svelte';
  import Bar from '../frame/Bar.svelte';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import Toast from '../ui/Toast.svelte';
  import { personOf, sort, unsure, type Face, type Group } from './api';
  import { keepUp, make } from './doing';
  import FacePicture from './FacePicture.svelte';

  let { id }: { id: string } = $props();

  /** As many as somebody can look at with care */
  const some = 48;
  let person = $state.raw<Group>();
  let faces = $state.raw<Face[]>([]);
  let wrong = $state.raw<string[]>([]);
  let failed = $state<'gone' | 'problem'>();
  /** Until the next faces are here, so that nobody answers twice for the same ones. */
  let busy = $state(false);
  let saving = false;

  const load = (signal?: AbortSignal) => Promise.all([personOf(id, signal), unsure(id, some, signal)]);

  /** Also after any other change of a person, when most of the faces are still the same ones. */
  function loaded([one, found]: [Group, Face[]]) {
    person = one;
    faces = found;
    wrong = wrong.filter((id) => found.some((face) => face.id === id));
    failed = undefined;
    busy = saving;
  }

  $effect(() => keepUp(load, loaded, (why) => (failed = why)));

  const right = $derived(faces.length - wrong.length);

  /** The ID in the address can be that of somebody who is part of another person now. */
  async function save({ id: now, name }: Group) {
    busy = saving = true;
    const are = faces.map(({ id }) => id).filter((face) => !wrong.includes(face));
    if (!(await make(() => sort(now, { are, are_not: wrong }).finally(() => (saving = false)), t.people.checked(faces.length, name)))) busy = false;
    window.scrollTo({ top: 0 });
  }
</script>

{#snippet back()}<Back href="/people/{id}" label={t.people.backTo(person?.name || t.people.unnamed)} />{/snippet}

<Bar title={person ? t.people.isThis(person.name || t.people.unnamed) : t.pages.people} before={back} />
<main>
  {#if failed}<p class="form-message error" role="alert">{failed === 'gone' ? t.people.gone : t.common.tryingAgain}</p>{/if}
  {#if person && faces.length}
    {@const present = person}
    <p>{t.people.clickWrong}</p>
    <ul>
      {#each faces as face, index (face.id)}
        {@const no = wrong.includes(face.id)}
        <li>
          <button
            class={{ no }} type="button" aria-label={t.people.face(index + 1)} aria-pressed={!no} disabled={busy}
            onclick={() => (wrong = no ? wrong.filter((other) => other !== face.id) : [...wrong, face.id])}
          ><FacePicture {face} />{#if no}<span><Icon name="close" /></span>{/if}</button>
        </li>
      {/each}
    </ul>
    <div class="end">
      <button class="primary-action" type="button" disabled={busy} onclick={() => save(present)}>{t.people.verdict(right, wrong.length, person.name || t.people.unnamed)}</button>
      {#if person.unsure > faces.length}<span>{t.people.left(person.unsure - faces.length)}</span>{/if}
    </div>
  {:else if person}
    <div class="none"><h2>{t.people.allChecked}</h2><a class="primary-action" href="/people/{id}">{t.people.toPhotos(person.name || t.people.unnamed)}</a></div>
  {/if}
</main>
<Toast above={faces.length > 0} />

<style>
  main {
    padding: 8px 24px 0 8px;
  }

  p {
    margin-bottom: 16px;
    color: var(--quiet);
  }

  ul {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(116px, 1fr));
    margin: 0;
    padding: 0;
    gap: 6px;
    list-style: none;
  }

  li button {
    position: relative;
    display: block;
    width: 100%;
    aspect-ratio: 1;
    overflow: hidden;
    border-radius: 8px;
  }

  .no > :global(:first-child) {
    opacity: 0.35;
    filter: grayscale(1);
  }

  li span {
    position: absolute;
    inset: 0;
    display: grid;
    place-items: center;
  }

  li span :global(svg) {
    width: 44px;
    height: 44px;
  }

  .end {
    position: sticky;
    bottom: 0;
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    padding: 14px 0 20px;
    gap: 8px 16px;
    background: var(--ground);
  }

  .end span {
    color: var(--quiet);
  }

  .none {
    display: grid;
    padding-top: 14vh;
    gap: 18px;
    justify-items: start;
  }

  @media (max-width: 700px) {
    main {
      padding: 8px 12px 0;
    }

    ul {
      grid-template-columns: repeat(auto-fill, minmax(84px, 1fr));
    }

    .end {
      bottom: calc(62px + env(safe-area-inset-bottom));
      padding-block: 10px;
    }
  }
</style>
