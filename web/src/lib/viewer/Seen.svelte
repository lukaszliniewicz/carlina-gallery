<!-- What a model has seen in a photo. Its tags are among the others, and a caption takes the place of its description. -->
<script lang="ts">
  import type { Details } from '../photos/api';
  import type { Change } from '../photos/changes';
  import { locale, t } from '../text';
  import Icon from '../ui/Icon.svelte';

  let { details, may, onchange }: { details: Details; may: boolean; onchange: (change: Change) => Promise<boolean> } = $props();

  let draft = $state<string>();
  let busy = $state(false);

  // What somebody changes here counts at once, and until the details are read again.
  let text = $derived(details.text?.text ?? '');
  let landmarks = $derived(details.landmarks?.names ?? []);
  /** The parts can come from different models. The last one is named. */
  const by = $derived([details.description, details.text, details.landmarks]
    .flatMap((part) => (part?.model && part.at ? [{ model: part.model, at: part.at }] : []))
    .sort((one, other) => Date.parse(other.at) - Date.parse(one.at))[0]);
  const day = new Intl.DateTimeFormat(locale, { dateStyle: 'long' });

  async function change(what: Change) {
    busy = true;
    const done = await onchange(what);
    busy = false;
    return done;
  }

  async function save(event: SubmitEvent) {
    event.preventDefault();
    const given = draft;
    const written = given?.trim() ?? '';
    if (written !== text) {
      if (!(await change({ text: written }))) return;
      text = written;
    }
    if (draft === given) draft = undefined;
  }

  /** The gallery gets the whole list each time, so the next one must not have this name again. */
  async function remove(name: string) {
    const without = () => landmarks.filter((other) => other !== name);
    if (await change({ landmarks: without() })) landmarks = without();
  }
</script>

<details>
  <summary><Icon name="right" />{t.photo.description}</summary>
  {#if details.description}<p>{details.description.text}</p>{/if}
  {#if landmarks.length}
    <h3>{t.seen.landmarks}</h3>
    <ul>
      {#each landmarks as name, index (index)}
        <li>
          {name}
          {#if may}
            <button type="button" disabled={busy} aria-label={t.seen.removeName(name)} onclick={() => remove(name)}>{t.seen.remove}</button>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
  {#if draft !== undefined}
    <form class="field" onsubmit={save}>
      <label for="seen-text">{t.seen.text}</label>
      <!-- svelte-ignore a11y_autofocus (somebody has just asked for this field) -->
      <textarea id="seen-text" rows="5" maxlength="8192" autofocus bind:value={draft}></textarea>
      <div class="actions">
        <button class="primary-action" disabled={busy}>{t.common.save}</button>
        <button class="quiet-action" type="button" onclick={() => (draft = undefined)}>{t.common.cancel}</button>
      </div>
    </form>
  {:else if text || (may && details.text?.corrected)}
    <h3>{t.seen.text} {#if may}<button type="button" aria-label={t.seen.changeText} onclick={() => (draft = text)}>{t.photo.change}</button>{/if}</h3>
    {#if text}<p class="text">{text}</p>{/if}
  {/if}
  {#if by}<p class="by">{t.seen.by(by.model, day.format(new Date(by.at)))}</p>{/if}
</details>

<style>
  details {
    margin-top: 26px;
    padding-top: 18px;
    border-top: 1px solid var(--line);
  }

  p,
  ul,
  form {
    margin-top: 10px;
  }

  h3 {
    display: flex;
    margin-top: 18px;
    align-items: center;
    justify-content: space-between;
    font-size: 16px;
  }

  ul {
    padding: 0;
    list-style: none;
  }

  li {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
  }

  h3 button,
  li button {
    min-height: 44px;
    margin: -8px;
    padding: 0 8px;
    color: var(--thistle);
    font: 400 15px var(--text);
  }

  .text {
    overflow-wrap: anywhere;
    white-space: pre-line;
  }

  .by {
    color: var(--quiet);
    font-size: 15px;
  }

  textarea {
    resize: vertical;
  }
</style>
