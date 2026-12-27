<!-- What is known about a photo. The list already knows some of it, so that is there at once. -->
<script lang="ts">
  import { detailsOf, type Details, type Photo } from '../photos/api';
  import { moment } from '../photos/dates';
  import { cameraName, cameraSettings, measures } from '../photos/facts';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';

  let { photo }: { photo: Photo } = $props();

  let answer = $state.raw<Details>();
  let problem = $state(false);
  const details = $derived(answer?.photo.id === photo.id ? answer : undefined);
  const settings = $derived(details?.camera ? cameraSettings(details.camera) : '');

  $effect(() => {
    const { id } = photo;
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
  {#if details?.caption}<p class="caption">{details.caption}</p>{/if}
  <dl>
    <div>
      <dt><Icon name="date" /><span class="sr-only">{t.photo.date}</span></dt>
      <dd>{photo.taken ? moment(photo.taken, photo.day_only) : t.photo.noDate}</dd>
      {#if details?.taken_from === 'person'}<dd>{t.photo.byHand}</dd>{/if}
    </div>
    {#if photo.place || details?.location}
      <div>
        <dt><Icon name="place" /><span class="sr-only">{t.photo.place}</span></dt>
        {#if photo.place}<dd>{photo.place}</dd>{/if}
        {#if details?.location}<dd>{details.location.latitude.toFixed(5)}, {details.location.longitude.toFixed(5)}</dd>{/if}
        {#if details?.location?.from === 'person'}<dd>{t.photo.byHand}</dd>{/if}
      </div>
    {/if}
    {#if details?.camera}
      <div>
        <dt><Icon name="camera" /><span class="sr-only">{t.photo.camera}</span></dt>
        <dd>{cameraName(details.camera) || settings}</dd>
        {#if details.camera.lens}<dd>{details.camera.lens}</dd>{/if}
        {#if settings && cameraName(details.camera)}<dd>{settings}</dd>{/if}
      </div>
    {/if}
    <div>
      <dt><Icon name="file" /><span class="sr-only">{t.photo.file}</span></dt>
      <dd>{photo.name}</dd>
      <dd>{measures(photo, details?.file.size)}</dd>
      {#if details?.file.folder}<dd>{[details.file.source, details.file.folder.path].filter(Boolean).join(', ')}</dd>{/if}
    </div>
    {#if details?.albums.length}
      <div>
        <dt><Icon name="album" /><span class="sr-only">{t.photo.albums}</span></dt>
        <dd>{details.albums.map(({ name }) => name).join(', ')}</dd>
      </div>
    {/if}
    {#if details?.tags.length}
      <div>
        <dt><Icon name="tag" /><span class="sr-only">{t.photo.tags}</span></dt>
        <dd class="tags">{#each details.tags as tag (tag.id)}<span>{tag.name}</span>{/each}</dd>
      </div>
    {/if}
    {#if details?.added_by}
      <div>
        <dt><Icon name="person" /><span class="sr-only">{t.photo.addedBy}</span></dt>
        <dd>{t.photo.addedBy} {details.added_by}</dd>
      </div>
    {/if}
  </dl>
  {#if details?.description}
    <details><summary>{t.photo.description}</summary><p>{details.description.text}</p></details>
  {/if}
  {#if problem}<p class="form-message error" role="alert">{t.common.loadProblem}</p>{/if}
</aside>

<style>
  aside {
    width: 348px;
    padding: 22px 22px 40px;
    overflow-y: auto;
    overscroll-behavior: contain;
    background: var(--panel);
  }

  .caption {
    margin-bottom: 20px;
    font-size: 18px;
  }

  dl {
    display: grid;
    margin: 0;
    gap: 18px;
  }

  dl > div {
    display: grid;
    grid-template-columns: 34px 1fr;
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

  .tags {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }

  .tags span {
    padding: 5px 12px;
    border-radius: 18px;
    background: var(--press);
    font-size: 15px;
  }

  details {
    margin-top: 20px;
    border-top: 1px solid var(--line);
  }

  summary {
    padding: 12px 0;
    cursor: pointer;
  }

  details p {
    padding-bottom: 16px;
    color: var(--quiet);
    font-size: 15px;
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
