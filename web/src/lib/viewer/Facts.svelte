<!-- What is known about a photo. The list already knows some of it, so that is there at once. -->
<script lang="ts">
  import { give, personOf, sort, unmark, type Group } from '../people/api';
  import CutOut from '../people/CutOut.svelte';
  import { whenPeopleChange } from '../people/doing';
  import FacePicture from '../people/FacePicture.svelte';
  import Naming from '../people/Naming.svelte';
  import WhoIs from '../people/WhoIs.svelte';
  import { detailsOf, type Details, type Photo } from '../photos/api';
  import type { Question } from '../photos/Asking.svelte';
  import type { Change } from '../photos/changes';
  import { moment } from '../photos/dates';
  import { cameraName, cameraSettings, measures } from '../photos/facts';
  import { addressOf, type Condition } from '../search/labels';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import { message } from '../ui/message.svelte';
  import Seen from './Seen.svelte';

  let { photo, changes, readonly, onday, onask, onmark, onchange }: {
    photo: Photo;
    /** Another number means that something about the photo has changed. */
    changes: number;
    readonly: boolean;
    /** Shows all photos, at the day of this one. */
    onday?: () => void;
    onask: (question: Question) => void;
    /** Somebody is in the photo whom the gallery has not found. */
    onmark: () => void;
    /** Whether that has worked */
    onchange: (change: Change) => Promise<boolean>;
  } = $props();

  let answer = $state.raw<Details>();
  let problem = $state(false);
  const details = $derived(answer?.photo.id === photo.id ? answer : undefined);
  /** All photos that have this in common with the one on the stage. */
  const alike = (...condition: Condition) => addressOf('/', [condition]);
  const may = $derived(readonly ? undefined : details?.may);
  const mayPlace = $derived(may?.correct && session.mayPlace(photo.library));
  const memberships = $derived(session.current?.memberships ?? []);
  const library = $derived(memberships.length > 1 ? memberships.find(({ library_id }) => library_id === photo.library) : undefined);
  const settings = $derived(details?.camera ? cameraSettings(details.camera) : '');
  const camera = $derived(details?.camera ? cameraName(details.camera) : '');

  /** Another number means that somebody here has got a name or lost one. */
  let names = $state(0);
  $effect(() => whenPeopleChange(() => names++));
  let naming = $state.raw<Group>();
  type FaceIn = NonNullable<Details['faces']>[number];
  /** Somebody here who may be another person */
  let wrong = $state.raw<FaceIn>();
  const mayName = $derived(!readonly && session.mayChange(photo.library));
  const mayMark = $derived(mayName && details && session.config?.people);
  /** Nobody is asked again about a stranger whom somebody has hidden. */
  const faces = $derived(details?.faces?.filter(({ person }) => person.name || !person.hidden) ?? []);
  const ask = (id: string) => personOf(id).then((group) => (naming = group), () => message.say(t.common.loadProblem));

  /** A caption while somebody writes it. It belongs to one photo, so it does not move on to the next. */
  let draft = $state<{ id: string; text: string }>();

  async function save(event: SubmitEvent) {
    event.preventDefault();
    const written = draft;
    const text = written?.text.trim() ?? '';
    // What somebody has written stays there if it could not be saved, and so does what they write about the next photo.
    if (text !== (details?.caption ?? '') && !(await onchange({ caption: text }))) return;
    if (draft === written) draft = undefined;
  }

  $effect(() => {
    const { id } = photo;
    void changes;
    void names;
    const under = new AbortController();
    problem = false;
    // Nobody reads the details of photos that only pass by.
    const soon = setTimeout(async () => {
      try {
        answer = await detailsOf(id, under.signal);
      } catch {
        problem = !under.signal.aborted;
      }
    }, 120);
    return () => {
      clearTimeout(soon);
      under.abort();
    };
  });
</script>

<aside aria-label={t.photo.details}>
  {#if draft?.id === photo.id}
    <form class="field" onsubmit={save}>
      <label for="caption">{t.photo.caption}</label>
      <!-- svelte-ignore a11y_autofocus (somebody has just asked for this field) -->
      <textarea id="caption" rows="3" maxlength="2000" autofocus bind:value={draft.text}></textarea>
      <div class="actions">
        <button class="primary-action">{t.common.save}</button>
        <button class="quiet-action" type="button" onclick={() => (draft = undefined)}>{t.common.cancel}</button>
      </div>
    </form>
  {:else if details?.caption || may?.change}
    <div class="caption">
      {#if details?.caption}<p>{details.caption}</p>{/if}
      {#if may?.change}
        <button class="fix" type="button" aria-label={details?.caption ? t.photo.changeCaption : undefined} onclick={() => (draft = { id: photo.id, text: details?.caption ?? '' })}>
          {details?.caption ? t.photo.change : t.photo.addCaption}
        </button>
      {/if}
    </div>
  {/if}
  <dl>
    <div>
      <dt><Icon name="date" /><span class="sr-only">{t.photo.date}</span></dt>
      <dd>{#if photo.taken && onday}<button class="link" type="button" title={t.photo.inTimeline} onclick={onday}>{moment(photo.taken, photo.day_only)}</button>{:else}{photo.taken ? moment(photo.taken, photo.day_only) : t.photo.noDate}{/if}</dd>
      {#if may?.correct}<dd class="fix"><button type="button" aria-label={t.photo.changeDate} onclick={() => onask('date')}>{t.photo.change}</button></dd>{/if}
      {#if details?.taken_from === 'person'}<dd>{t.photo.byHand}</dd>{/if}
    </div>
    {#if photo.place || details?.location || mayPlace}
      <div>
        <dt><Icon name="place" /><span class="sr-only">{t.photo.place}</span></dt>
        {#if photo.place || !details?.location}<dd>{#if photo.place && details?.location?.place}<a href={alike('place', String(details.location.place))}>{photo.place}</a>{:else}{photo.place ?? t.photo.noPlace}{/if}</dd>{/if}
        {#if mayPlace}<dd class="fix"><button type="button" aria-label={t.photo.changePlace} onclick={() => onask('place')}>{t.photo.change}</button></dd>{/if}
        {#if details?.location}<dd>{details.location.latitude.toFixed(5)}, {details.location.longitude.toFixed(5)}</dd>{/if}
        {#if details?.location?.from === 'person'}<dd>{t.photo.byHand}</dd>{/if}
      </div>
    {/if}
    {#if details?.camera}
      <div>
        <dt><Icon name="camera" /><span class="sr-only">{t.photo.camera}</span></dt>
        <dd>{#if details.camera.model}<a href={alike('camera', details.camera.model)}>{camera}</a>{:else}{camera || settings}{/if}</dd>
        {#if details.camera.lens}<dd>{details.camera.lens}</dd>{/if}
        {#if settings && camera}<dd>{settings}</dd>{/if}
      </div>
    {/if}
    <div>
      <dt><Icon name="file" /><span class="sr-only">{t.photo.file}</span></dt>
      <dd>{photo.name}</dd>
      {#if may?.files}<dd class="fix"><button type="button" aria-label={t.photo.changeName} onclick={() => onask('name')}>{t.photo.change}</button></dd>{/if}
      <dd>{measures(photo, details?.file.size)}</dd>
      {#if details?.file.folder}
        {@const { source, folder: { id, path } } = details.file}
        <dd>{#if source && path}{`${source}, `}{/if}<a href="/folders/{id}">{path || source}</a></dd>
      {/if}
      {#if may?.files}<dd><button class="fix" type="button" onclick={() => onask('folder')}>{t.actions.folderLong}</button></dd>{/if}
      {#if details?.may.no_download}<dd>{t.photo.noDownload}</dd>{/if}
    </div>
    {#if library}
      <div>
        <dt><Icon name="photos" /><span class="sr-only">{t.photo.library}</span></dt>
        <dd><a href={alike('library', library.library_id)}>{library.library_name}</a></dd>
      </div>
    {/if}
    {#if faces.length || mayMark}
      <div>
        <dt><Icon name="people" /><span class="sr-only">{t.pages.people}</span></dt>
        <dd>
          <ul>
            {#each faces as one (one.face.id)}
              {@const { person } = one}
              <li>
                <span class="face">{@render faceOf(one)}</span>
                {#if person.name}
                  <a href="/people/{person.id}">{person.name}</a>
                  {#if mayName}
                    <button
                      class="change" type="button" aria-label={t.people.changeWho(person.name)} title={t.people.changeWho(person.name)} onclick={() => (wrong = one)}
                    ><Icon name="pencil" /></button>
                  {/if}
                {:else if mayName}<button type="button" onclick={() => ask(person.id)}>{t.people.who}</button>{/if}
              </li>
            {/each}
            {#if mayMark}<li><button type="button" onclick={onmark}>{t.people.mark}</button></li>{/if}
          </ul>
        </dd>
      </div>
    {/if}
    {#if details?.albums.length}
      <div>
        <dt><Icon name="album" /><span class="sr-only">{t.photo.albums}</span></dt>
        {#each details.albums as album (album.id)}<dd class="album"><a href="/albums/{album.id}">{album.name}</a></dd>{/each}
      </div>
    {/if}
    {#if details?.tags.length || may?.change}
      <div>
        <dt><Icon name="tag" /><span class="sr-only">{t.photo.tags}</span></dt>
        <dd class="tags">
          {#each details?.tags ?? [] as tag (tag.id)}<a href={alike('tag', tag.id)}>{tag.name}</a>{/each}
          {#if may?.change}
            <button type="button" aria-label={details?.tags.length ? t.photo.changeTags : undefined} onclick={() => onask('tags')}>
              {details?.tags.length ? t.photo.change : t.photo.addTags}
            </button>
          {/if}
        </dd>
      </div>
    {/if}
    {#if photo.rating || may?.change}
      <div>
        <dt class="sr-only">{t.photo.rating}</dt>
        <dd class="stars">
          {#each [1, 2, 3, 4, 5] as stars (stars)}
            {#if may?.change}
              <button
                class={{ on: stars <= (photo.rating ?? 0) }} type="button" aria-label={t.photo.stars(stars)} aria-pressed={photo.rating === stars}
                onclick={() => onchange({ rating: photo.rating === stars ? null : stars })}
              ><Icon name="star" /></button>
            {:else if stars <= (photo.rating ?? 0)}<Icon name="star" />{/if}
          {/each}
          {#if !may?.change}<span class="sr-only">{t.photo.stars(photo.rating ?? 0)}</span>{/if}
        </dd>
      </div>
    {/if}
    {#if details?.may.like}
      <div>
        <dt><Icon name="photos" /></dt>
        <dd><a href={alike('like', photo.id)}>{t.search.similar}</a></dd>
      </div>
    {/if}
    {#if details?.added_by}
      <div>
        <dt><Icon name="person" /><span class="sr-only">{t.photo.addedBy}</span></dt>
        <dd>{t.photo.addedBy} {details.added_by}</dd>
      </div>
    {/if}
  </dl>
  {#if details && (details.description || details.text?.text || details.text?.corrected || details.landmarks?.names.length)}
    {#key photo.id}<Seen {details} may={may?.change === true} {onchange} />{/key}
  {/if}
  {#if problem}<p class="form-message error" role="alert">{t.common.loadProblem}</p>{/if}
</aside>
{#if naming}<Naming groups={[naming]} onclose={() => (naming = undefined)} />{/if}
{#if wrong}
  {@const one = wrong}
  {@const { face: { id }, by_hand: byHand, person } = one}
  <WhoIs
    library={photo.library} except={person.id} picture={one.area && picture} save={(who) => give([id], who)} said={t.people.given} onclose={() => (wrong = undefined)}
    otherwise={byHand
      ? { label: t.people.unmark(person.name), run: () => unmark(id), said: t.people.unmarked(person.name) }
      : { label: t.people.not(person.name), run: () => sort(person.id, { are_not: [id] }), said: t.people.notIn(t.photos.count(1), person.name) }}
  />
  {#snippet picture()}{@render faceOf(one)}{/snippet}
{/if}

{#snippet faceOf({ face, area }: FaceIn)}
  {#if face.picture || !area}<FacePicture {face} />{:else}<CutOut {photo} {area} />{/if}
{/snippet}

<style>
  aside {
    width: 348px;
    padding: 22px 22px 40px;
    overflow-y: auto;
    overscroll-behavior: contain;
    background: var(--panel);
  }

  .caption,
  form {
    margin-bottom: 20px;
  }

  .caption p {
    font-size: 18px;
    overflow-wrap: anywhere;
    white-space: pre-line;
  }

  form textarea {
    resize: vertical;
  }

  .fix,
  .tags button {
    color: var(--thistle);
    font-size: 15px;
  }

  button.fix,
  .fix button {
    min-height: 44px;
    margin: -10px -8px;
    padding: 0 8px;
  }

  button.fix {
    margin-block: 0 -10px;
  }

  dl {
    display: grid;
    margin: 0;
    gap: 18px;
  }

  dl > div {
    display: grid;
    grid-template-columns: 34px 1fr auto;
  }

  dt {
    grid-row: span 3;
    color: var(--quiet);
  }

  dd {
    grid-column: 2;
    margin: 0;
    overflow-wrap: anywhere;
  }

  dd + dd {
    color: var(--quiet);
    font-size: 15px;
  }

  dd.fix {
    grid-row: 1;
    grid-column: 3;
  }

  ul {
    display: grid;
    margin: -8px 0;
    padding: 0;
    gap: 4px;
    list-style: none;
  }

  li {
    display: flex;
    align-items: center;
    min-height: 44px;
    gap: 10px;
  }

  li a {
    overflow-wrap: anywhere;
  }

  li button {
    min-height: 44px;
    color: var(--thistle);
  }

  .face {
    flex: none;
    width: 40px;
    height: 40px;
    overflow: hidden;
    border-radius: 50%;
  }

  li .change {
    display: grid;
    width: 44px;
    margin-left: auto;
    color: var(--quiet);
    place-items: center;
  }

  .stars {
    display: flex;
    color: var(--thistle);
  }

  .stars button {
    display: grid;
    width: 36px;
    height: 40px;
    margin: -8px 0;
    color: var(--quiet);
    place-items: center;
  }

  .stars button:first-child {
    margin-left: -7px;
  }

  .stars .on {
    color: var(--thistle);
  }

  .stars .on :global(svg) {
    fill: currentColor;
  }

  .tags {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }

  dd a,
  .link {
    text-underline-offset: 3px;
  }

  .link {
    min-height: 44px;
    margin-block: -10px;
    text-align: left;
    text-decoration: underline;
  }

  dd + .album {
    color: inherit;
    font-size: inherit;
  }

  .tags a {
    padding: 5px 12px;
    border-radius: 18px;
    background: var(--press);
    font-size: 15px;
    text-decoration: none;
  }

  .tags a:hover {
    background: var(--line);
  }

  .tags button {
    min-height: 34px;
    padding: 0 8px;
  }

  .tags button:first-child {
    margin: -6px 0 0 -8px;
  }

  .form-message {
    margin-top: 20px;
  }

  @media (max-width: 700px) {
    aside {
      width: auto;
    }
  }
</style>
