<script lang="ts">
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import Icon from '../ui/Icon.svelte';
  import { act } from './actions';
  import type { Asked } from './Asking.svelte';
  import { placesCalled, type Change, type KnownPlace } from './changes';
  import { countryName, positionIn } from './places-by-hand';

  let { list, target, count, onclose }: Asked = $props();

  let text = $state('');
  /** An answer belongs to the words that were asked for, so that Enter never takes a place of other words. */
  let answer = $state.raw<{ text: string; places: KnownPlace[] }>();
  let busy = $state(false);
  const wanted = $derived(text.trim());
  const position = $derived(positionIn(wanted));
  const found = $derived(position || wanted.length < 2 ? undefined : answer?.places);

  $effect(() => {
    const name = wanted;
    if (name.length < 2 || position) return;
    const under = new AbortController();
    const soon = setTimeout(async () => {
      try {
        answer = { text: name, places: await placesCalled(name, under.signal) };
      } catch {
        if (!under.signal.aborted) answer = undefined;
      }
    }, 150);
    return () => {
      clearTimeout(soon);
      under.abort();
    };
  });

  async function change(location: Extract<Change, { location: unknown }>['location']) {
    if (busy) return;
    busy = true;
    if (await act(list, target, [{ location }], t.done.place)) onclose(true);
    busy = false;
  }

  function enter(event: SubmitEvent) {
    event.preventDefault();
    if (position) void change(position);
    else if (found?.length && answer?.text === wanted) void change({ place: found[0].id });
  }
</script>

<Dialog title={t.placeDialog.title(t.photos.count(count))} onclose={() => onclose(false)}>
  <form class="field" onsubmit={enter}>
    <label for="place">{t.placeDialog.search}</label>
    <input id="place" bind:value={text} maxlength="100" autocomplete="off" aria-describedby="place-help" />
    <small id="place-help">{t.placeDialog.searchHelp}</small>
  </form>
  <ul aria-live="polite">
    {#if position}
      <li><button type="button" disabled={busy} onclick={() => change(position)}><Icon name="place" />{t.placeDialog.position(position.latitude, position.longitude)}</button></li>
    {:else if found}
      {#each found as place (place.id)}
        <li>
          <button type="button" disabled={busy} onclick={() => change({ place: place.id })}>
            <Icon name="place" /><span>{place.name}<small>{[place.region, countryName(place.country)].filter(Boolean).join(', ')}</small></span>
          </button>
        </li>
      {:else}<li class="nothing">{t.placeDialog.nothing}</li>{/each}
    {/if}
  </ul>
  <div class="others">
    <button class="text-action" type="button" disabled={busy} onclick={() => change(null)}>{t.placeDialog.fromFile}</button>
    <button class="text-action" type="button" disabled={busy} onclick={() => change({ none: true })}>{t.placeDialog.none}</button>
  </div>
</Dialog>

<style>
  ul {
    min-height: 60px;
    margin: 10px -8px;
    padding: 0;
    list-style: none;
  }

  li button {
    display: flex;
    align-items: center;
    width: 100%;
    min-height: 52px;
    padding: 6px 8px;
    gap: 12px;
    border-radius: 8px;
    text-align: start;
  }

  li button:hover {
    background: var(--panel);
  }

  li small {
    display: block;
    color: var(--quiet);
    line-height: 1.3;
  }

  .nothing {
    padding: 12px 8px;
    color: var(--quiet);
  }

  .others {
    display: flex;
    flex-wrap: wrap;
    gap: 12px 20px;
  }
</style>
