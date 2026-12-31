<!-- How the previews look: the choices, what is behind them, what they mean here, and a comparison on a photo. -->
<script lang="ts">
  import type { AuthenticatedSession } from '../auth';
  import { t } from '../text';
  import Explain from '../ui/Explain.svelte';
  import Icon from '../ui/Icon.svelte';
  import { formats, highest, lowest, ownNumber, qualities, roughSize } from './api';
  import type { Previews } from './choosing.svelte';
  import Compare from './Compare.svelte';
  import Meaning from './Meaning.svelte';

  let { auth, previews }: { auth: AuthenticatedSession; previews: Previews } = $props();

  const id = $props.id();
  let comparing = $state(false);
  let advanced = $state(false);
  const meanings = $derived(previews.meanings);
  /** What large previews in advance add to the rest of the choice */
  const more = $derived((previews.meaningOf({ ...previews.choice, large_in_advance: true })?.bytes ?? 0) - (previews.meaningOf({ ...previews.choice, large_in_advance: false })?.bytes ?? 0));
  /** As long as somebody has no number of their own, it is the one behind the name. */
  const chosen = $derived(previews.meaningOf(previews.choice));
  const number = $derived(ownNumber(previews.choice.quality) ?? chosen?.encoder_quality ?? 79);
  const behind = $derived(qualities.map((quality) => previews.meaningOf({ ...previews.choice, quality })?.encoder_quality));

  // The page keeps asking what applies. Only another number opens this again after somebody has closed it.
  const applied = $derived(ownNumber(previews.now?.quality));
  $effect(() => {
    if (applied) advanced = true;
  });
</script>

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
                <td>{previews.meaningOf({ format: 'jpeg', quality, large_in_advance: true })?.score}</td>
                {#each formats as format (format)}<td>{previews.meaningOf({ format, quality, large_in_advance: true })?.encoder_quality}</td>{/each}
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
      <input type="radio" name="quality" value={quality} bind:group={previews.choice.quality} />
      <span><strong>{name}</strong><small>{help}</small></span>
    </label>
  {/each}
  <details bind:open={advanced}>
    <summary><Icon name="right" />{t.previewSettings.own.open}</summary>
    <label class="choice">
      <input type="radio" name="quality" value={`q${number}`} bind:group={previews.choice.quality} />
      <span><strong>{t.previewSettings.own.name}</strong><small>{t.previewSettings.own.help}</small></span>
    </label>
    <div class="number">
      <input
        type="range" min={lowest} max={highest} value={number} aria-label={t.previewSettings.own.number} aria-describedby="{id}-behind"
        oninput={(event) => (previews.choice.quality = `q${event.currentTarget.valueAsNumber}`)}
      />
      <output>{number}</output>
      {#if chosen}
        <p>
          {chosen.score ? t.previewSettings.own.score(chosen.score) : t.previewSettings.own.unmeasured}
          {#if meanings?.photos && more > 0}{t.previewSettings.own.each(roughSize(more / meanings.photos))}{/if}
        </p>
      {/if}
      {#if behind.every(Boolean)}<small id="{id}-behind">{t.previewSettings.own.behind(behind as number[], t.previewSettings.formats[previews.choice.format].name)}</small>{/if}
    </div>
  </details>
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
      <input type="radio" name="format" value={format} bind:group={previews.choice.format} />
      <span><strong>{name}</strong><small>{help}</small></span>
    </label>
  {/each}
</div>

<div class="actions"><button class="secondary-action" type="button" onclick={() => (comparing = true)}>{t.previewSettings.compare.open}</button></div>

<label class="choice">
  <input type="checkbox" bind:checked={previews.choice.large_in_advance} />
  <span>
    <strong>{t.previewSettings.inAdvance}</strong>
    <small>{t.previewSettings.inAdvanceHelp} {#if meanings && more > 0}{t.previewSettings.inAdvanceSpace(roughSize(more), meanings.photos)}{/if}</small>
  </span>
</label>

{#if meanings}<Meaning {meanings} choice={previews.choice} now={previews.now} />{/if}
{#if comparing}
  <Compare {auth} chosen={previews.choice} onclose={() => (comparing = false)} onchoose={(chosen) => (previews.choice = { ...previews.choice, ...chosen })} />
{/if}

<style>
  .choices {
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

  .number {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto;
    align-items: center;
    padding: 6px 0 6px 32px;
    gap: 4px 16px;
  }

  .number input {
    width: 100%;
    height: 44px;
    margin: 0;
    accent-color: var(--thistle);
  }

  output {
    min-width: 2ch;
    font-size: 20px;
    font-weight: 600;
    font-variant-numeric: tabular-nums;
    text-align: end;
  }

  .number p,
  .number small {
    grid-column: 1 / -1;
  }

  .number small {
    color: var(--quiet);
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
</style>
