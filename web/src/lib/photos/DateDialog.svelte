<script lang="ts">
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { act } from './actions';
  import type { Asked } from './Asking.svelte';
  import type { Change } from './changes';
  import { moment, moved } from './dates';

  let { list, target, count, photos, onclose }: Asked = $props();

  const first = $derived(photos.find(({ taken }) => taken));
  // Several photos with a wrong date usually come from a camera with a wrong clock.
  let shifts = $derived(count > 1 && Boolean(first));
  let day = $derived(first?.taken?.slice(0, 10) ?? '');
  let time = $derived(first?.day_only ? '' : (first?.taken?.slice(11, 16) ?? ''));
  let earlier = $state(false);
  let by = $state({ days: 0, hours: 1, minutes: 0 });
  let busy = $state(false);

  const minutes = $derived((earlier ? -1 : 1) * (((by.days || 0) * 24 + (by.hours || 0)) * 60 + (by.minutes || 0)));

  /** A day has no minutes, so it only moves by whole days. */
  const after = $derived(first?.taken && (first.day_only && minutes % 1440 ? first.taken : moved(first.taken, minutes)));

  async function change(taken: Extract<Change, { taken: unknown }>['taken']) {
    busy = true;
    if (await act(list, target, [{ taken }], t.done.date)) onclose(true);
    busy = false;
  }

  function save(event: SubmitEvent) {
    event.preventDefault();
    if (shifts) void change({ shift_minutes: minutes });
    else void change({ at: time ? `${day}T${time}` : day });
  }
</script>

<Dialog title={t.dateDialog.title(t.photos.count(count))} onclose={() => onclose(false)}>
  <form onsubmit={save}>
    {#if count > 1 && first}
      <fieldset class="how">
        <legend>{t.dateDialog.how}</legend>
        <label class="choice"><input type="radio" value={true} bind:group={shifts} /><span><strong>{t.dateDialog.shift}</strong><small>{t.dateDialog.shiftHelp}</small></span></label>
        <label class="choice"><input type="radio" value={false} bind:group={shifts} /><span><strong>{t.dateDialog.same}</strong><small>{t.dateDialog.sameHelp}</small></span></label>
      </fieldset>
    {/if}
    {#if shifts && first?.taken && after}
      <div class="fields">
        <div class="field way">
          <label for="way">{t.dateDialog.direction}</label>
          <select id="way" bind:value={earlier}><option value={false}>{t.dateDialog.later}</option><option value={true}>{t.dateDialog.earlier}</option></select>
        </div>
        {#each ['days', 'hours', 'minutes'] as const as unit (unit)}
          <div class="field number">
            <label for={unit}>{t.dateDialog[unit]}</label>
            <input id={unit} type="number" min="0" max={unit === 'days' ? 40000 : unit === 'hours' ? 23 : 59} bind:value={by[unit]} />
          </div>
        {/each}
      </div>
      <p>{t.dateDialog.example(moment(first.taken, first.day_only), moment(after, first.day_only))}</p>
    {:else}
      <div class="fields">
        <div class="field"><label for="day">{t.dateDialog.day}</label><input id="day" type="date" min="1800-01-01" max="2100-12-31" required bind:value={day} /></div>
        <div class="field"><label for="time">{t.dateDialog.time}</label><input id="time" type="time" bind:value={time} aria-describedby="time-help" /></div>
      </div>
      <p id="time-help">{t.dateDialog.timeHelp}</p>
    {/if}
    <div class="actions">
      <button class="primary-action" disabled={busy || (shifts && !minutes)}>{t.common.save}</button>
      <button class="secondary-action" type="button" onclick={() => onclose(false)}>{t.common.cancel}</button>
    </div>
    <button class="text-action" type="button" disabled={busy} onclick={() => change(null)}>{t.dateDialog.fromFile}</button>
  </form>
</Dialog>

<style>
  form,
  .how {
    display: grid;
    gap: 16px;
  }

  .fields {
    display: flex;
    flex-wrap: wrap;
    gap: 12px;
  }

  .field {
    flex: 1 1 130px;
  }

  .number {
    flex: 1 1 76px;
  }

  p {
    color: var(--quiet);
  }

  @media (max-width: 480px) {
    .way {
      flex-basis: 100%;
    }
  }
</style>
