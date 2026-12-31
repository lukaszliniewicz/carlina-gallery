<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession } from './auth';
  import { LiveSetting } from './live-setting.svelte';
  import { formats, getMeanings, qualities, roughSize, same, type Choice, type Meanings } from './preview-choice/api';
  import Compare from './preview-choice/Compare.svelte';
  import Meaning from './preview-choice/Meaning.svelte';
  import { t } from './text';
  import Explain from './ui/Explain.svelte';

  /**
   * `waiting` counts the photos that lack a picture, `failed` those whose file cannot be read, and `others` those with
   * pictures that were made after another choice. `photos` are all of them.
   */
  type Status = Choice & { waiting: number; failed: number; others: number; photos: number };

  let { auth }: { auth: AuthenticatedSession } = $props();

  const choiceOf = ({ format, quality, large_in_advance }: Choice): Choice => ({ format, quality, large_in_advance });

  let choice = $state<Choice>({ format: 'jpeg', quality: 'balanced', large_in_advance: false });
  /** What applies at present */
  let now = $state.raw<Choice>();
  let meanings = $state.raw<Meanings>();
  let comparing = $state(false);
  let saved = $state(false);

  // The page asks again every few seconds, which must not undo what somebody has just chosen.
  const setting = new LiveSetting<Status>('previews', t.previewSettings.loadProblem, (current) => {
    if (!now || same(choice, now)) choice = choiceOf(current);
    now = choiceOf(current);
    // Photos arrive, and the disk gets full, while the page is open.
    if (answered === turns && (Date.now() - explained > 60_000 || (current.photos && meanings?.photos === 0))) void explain();
  });
  const status = $derived(setting.status);
  const changed = $derived(!!now && !same(choice, now));

  const meaningOf = (choice: Choice) => meanings?.choices.find((one) => same(one, choice));
  /** What large previews in advance add to the rest of the choice */
  const more = $derived((meaningOf({ ...choice, large_in_advance: true })?.bytes ?? 0) - (meaningOf({ ...choice, large_in_advance: false })?.bytes ?? 0));

  /** What it takes to make previews again, because the files from before stay for another week. */
  const again = $derived.by(() => {
    const present = now && meaningOf(now);
    return present && meanings?.photos && status ? present.again_bytes * Math.min(1, (status.others || meanings.photos) / meanings.photos) : 0;
  });

  /** When the page last asked for the numbers. */
  let explained = 0;
  let turns = 0;
  /** The last turn with an answer. Until then, the page does not ask again by itself. */
  let answered = 0;

  // Without these numbers one can choose all the same.
  async function explain() {
    const turn = ++turns;
    explained = Date.now();
    const found = await getMeanings().catch(() => meanings);
    if (turn !== turns) return;
    meanings = found;
    answered = turn;
  }

  onMount(() => {
    void explain();
    return setting.follow(5);
  });

  const change = (method: 'PUT' | 'POST', below: string, failure: string, body?: unknown) =>
    setting.change(auth.csrf_token, method, below, failure, { body });

  async function save(event: SubmitEvent) {
    event.preventDefault();
    const wanted = choiceOf(choice);
    saved = await change('PUT', '', t.previewSettings.problem, wanted);
    if (saved) void explain();
  }
</script>

<div class="settings-view">
  <form class="settings-card settings-form" onsubmit={save} onchange={() => (saved = false)}>
    <fieldset disabled={!status || setting.busy}>
      <legend>{t.previewSettings.question}</legend>

      <p>{t.previewSettings.help}</p>

      <div class="choices" role="radiogroup" aria-labelledby="preview-quality">
        <div class="heading">
          <h3 id="preview-quality">{t.previewSettings.quality}</h3>
          <Explain about={t.previewSettings.behind.quality}>
            <p>{t.previewSettings.behind.score}</p>
            {#if meanings}
              <table>
                <thead>
                  <tr>
                    <th scope="col">{t.previewSettings.behind.name}</th>
                    <th scope="col">{t.previewSettings.behind.points}</th>
                    {#each formats as format (format)}<th scope="col">{t.previewSettings.formats[format].name}</th>{/each}
                  </tr>
                </thead>
                <tbody>
                  {#each qualities as quality (quality)}
                    <tr>
                      <th scope="row">{t.previewSettings.qualities[quality].name}</th>
                      <td>{meaningOf({ format: 'jpeg', quality, large_in_advance: true })?.score}</td>
                      {#each formats as format (format)}<td>{meaningOf({ format, quality, large_in_advance: true })?.encoder_quality}</td>{/each}
                    </tr>
                  {/each}
                </tbody>
              </table>
            {/if}
            <p>{t.previewSettings.behind.average}</p>
          </Explain>
        </div>
        {#each qualities as quality (quality)}
          {@const { name, help } = t.previewSettings.qualities[quality]}
          <label class="choice">
            <input type="radio" name="quality" value={quality} bind:group={choice.quality} />
            <span><strong>{name}</strong><small>{help}</small></span>
          </label>
        {/each}
      </div>

      <div class="choices" role="radiogroup" aria-labelledby="preview-format">
        <div class="heading">
          <h3 id="preview-format">{t.previewSettings.format}</h3>
          <Explain about={t.previewSettings.behind.format}>
            <p>{t.previewSettings.behind.others}</p>
            <p>{t.previewSettings.behind.encoder}</p>
          </Explain>
        </div>
        {#each formats as format (format)}
          {@const { name, help } = t.previewSettings.formats[format]}
          <label class="choice">
            <input type="radio" name="format" value={format} bind:group={choice.format} />
            <span><strong>{name}</strong><small>{help}</small></span>
          </label>
        {/each}
      </div>

      <label class="choice">
        <input type="checkbox" bind:checked={choice.large_in_advance} />
        <span>
          <strong>{t.previewSettings.inAdvance}</strong>
          <small>{t.previewSettings.inAdvanceHelp} {#if meanings && more > 0}{t.previewSettings.inAdvanceSpace(roughSize(more), meanings.photos)}{/if}</small>
        </span>
      </label>

      {#if meanings}<Meaning {meanings} {choice} {now} />{/if}

      <div class="actions">
        <button class="primary-action" type="submit" disabled={!changed}>{t.common.save}</button>
        <button class="secondary-action" type="button" onclick={() => (comparing = true)}>{t.previewSettings.compare.open}</button>
      </div>
    </fieldset>
    {#if saved}<p class="form-message success" role="status">{t.previewSettings.saved}</p>{/if}
    {#if setting.problem}<p class="form-message error" role="alert">{setting.problem}</p>{/if}
  </form>
  {#if comparing}
    <Compare
      {auth} chosen={choice} onclose={() => (comparing = false)}
      onchoose={(chosen) => { choice = { ...choice, ...chosen }; saved = false; }}
    />
  {/if}

  {#if status}
    <div class="settings-card settings-form">
      <div class="progress" role="status">
        <p>{status.waiting ? t.previewSettings.waiting(status.waiting) : t.previewSettings.ready}</p>
        {#if status.failed}
          <p>
            {t.previewSettings.failed(status.failed)}
            <button class="text-action" type="button" onclick={() => change('POST', '/retry', t.previewSettings.retryProblem)}>{t.common.tryAgain}</button>
          </p>
        {/if}
      </div>

      <div class="again">
        <p id="make-again-help">{status.others ? t.previewSettings.others(status.others) : t.previewSettings.againHelp}</p>
        {#if meanings && !changed && again > meanings.free_bytes}
          <p class="form-message error">{t.previewSettings.againSpace(roughSize(again), roughSize(meanings.free_bytes))}</p>
        {/if}
        <div class="actions">
          <button
            class="secondary-action" type="button" aria-describedby="make-again-help" disabled={setting.busy || changed}
            onclick={() => change('POST', '/remake', t.previewSettings.againProblem)}
          >{status.others ? t.previewSettings.againOthers : t.previewSettings.again}</button>
        </div>
      </div>
    </div>
  {/if}
</div>

<style>
  .choices,
  .again {
    display: grid;
    gap: 14px;
  }

  h3 {
    font-size: 16px;
  }

  .heading {
    display: flex;
    align-items: center;
    gap: 10px;
  }

  table {
    width: 100%;
    border-collapse: collapse;
    font-size: 15px;
  }

  th {
    font-weight: 600;
    text-align: start;
  }

  th,
  td {
    padding: 6px 12px 6px 0;
    border-bottom: 1px solid var(--line);
  }

  .again p {
    max-width: 62ch;
    color: var(--quiet);
  }
</style>
