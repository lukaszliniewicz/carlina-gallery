<!-- What a choice costs and brings: space, time, and how fast a photo opens. -->
<script lang="ts">
  import { roughly } from '../arrivals/duration';
  import { fileSize } from '../photos/facts';
  import { locale, t } from '../text';
  import { same, type Choice, type Meanings } from './api';

  /** `now` is the choice that applies at present. */
  let { meanings, choice, now }: { meanings: Meanings; choice: Choice; now?: Choice } = $props();

  const words = $derived(t.previewSettings.meaning);
  const chosen = $derived(meanings.choices.find((one) => same(one, choice)));
  const present = $derived(now && !same(now, choice) ? meanings.choices.find((one) => same(one, now)) : undefined);
  const difference = $derived(chosen && present ? chosen.bytes - present.bytes : 0);

  const seconds = (milliseconds: number) =>
    new Intl.NumberFormat(locale, { style: 'unit', unit: 'second', unitDisplay: 'long', maximumFractionDigits: 1, minimumFractionDigits: 1 })
      .format(milliseconds / 1000);
  /** Two digits are enough for an estimate. */
  const size = (bytes: number) => fileSize(Number(bytes.toPrecision(2)));
</script>

{#if chosen && meanings.photos}
  <div class="meaning" role="status">
    <h3>{words.title(meanings.photos)}</h3>
    <dl class="facts">
      <div>
        <dt>{words.space}</dt>
        <dd>
          {words.about(size(chosen.bytes))}{#if Math.abs(difference) >= 0.05 * chosen.bytes}{words.difference(size(Math.abs(difference)), difference < 0)}{/if}
        </dd>
      </div>
      <div>
        <dt>{words.time}</dt>
        <dd>{words.duration(roughly(chosen.seconds / 60))}</dd>
      </div>
      <div>
        <dt>{words.opens}</dt>
        <dd>{words.opening(seconds(chosen.opens_ms), chosen.first_opens_ms > 1.3 * chosen.opens_ms ? seconds(chosen.first_opens_ms) : undefined)}</dd>
      </div>
    </dl>
    {#if chosen.bytes > meanings.free_bytes + (present?.bytes ?? 0)}<p class="form-message error">{words.tooLarge(size(meanings.free_bytes))}</p>{/if}
    <small>{meanings.measured ? words.measured : words.estimated}</small>
  </div>
{/if}

<style>
  .meaning {
    display: grid;
    padding: 18px 20px;
    gap: 14px;
    border-radius: 10px;
    background: var(--panel);
  }

  h3 {
    font-size: 16px;
  }

  dl {
    grid-template-columns: repeat(auto-fit, minmax(min(180px, 100%), 1fr));
    column-gap: 24px;
  }

  small {
    color: var(--quiet);
  }
</style>
