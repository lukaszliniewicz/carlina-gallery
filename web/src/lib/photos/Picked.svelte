<!-- While photos are chosen, this takes the place of the bar. On a phone, the actions are at the lower edge. -->
<script lang="ts">
  import { session } from '../session.svelte';
  import { locale, t } from '../text';
  import Icon, { type IconName } from '../ui/Icon.svelte';
  import { act, download } from './actions';
  import { isTrash } from './question';
  import Asking, { type Question } from './Asking.svelte';
  import type { Chosen } from './chosen.svelte';
  import type { PhotoList } from './list.svelte';

  let { list, chosen }: { list: PhotoList; chosen: Chosen } = $props();

  let asking = $state<Question>();
  let busy = $state(false);

  const roles = $derived((session.current?.memberships ?? []).map(({ role }) => role));
  const mayChange = $derived(roles.some((role) => role !== 'viewer'));
  const mayCorrect = $derived(roles.some((role) => role === 'owner' || role === 'manager'));

  /** The photos stay chosen if nothing has come of it. */
  async function run(action: () => Promise<boolean>) {
    if (busy) return;
    busy = true;
    if (await action()) chosen.clear();
    busy = false;
  }

  const favourite = () => run(() => {
    const on = chosen.everything || !chosen.known().every((photo) => photo.favourite);
    return act(list, chosen, [{ favourite: on }], (photos) => t.done.favourite(photos, on));
  });
  const trash = () => run(() => act(list, chosen, [{ trash: true }], t.done.trash));
  const restore = () => run(() => act(list, chosen, [{ restore: true }], t.done.restore));
  const save = () => run(async () => {
    await download(chosen);
    return true;
  });

  type Button = { icon: IconName; name: string; title: string; run: () => void };
  const buttons: Button[] = $derived(isTrash(list.question) ? [
    { icon: 'restore', name: t.actions.restore, title: t.actions.restoreLong, run: restore }
  ] : [
    { icon: 'heart', name: t.actions.favourite, title: t.actions.favourite, run: favourite },
    { icon: 'album', name: t.actions.album, title: t.actions.albumLong, run: () => (asking = 'album') },
    ...(mayChange ? [{ icon: 'tag', name: t.actions.tags, title: t.actions.tagsLong, run: () => (asking = 'tags') } as Button] : []),
    { icon: 'download', name: t.actions.download, title: t.actions.downloadLong, run: save },
    ...(mayCorrect ? [
      { icon: 'date', name: t.actions.date, title: t.actions.dateLong, run: () => (asking = 'date') } as Button,
      { icon: 'place', name: t.actions.place, title: t.actions.placeLong, run: () => (asking = 'place') } as Button
    ] : []),
    ...(mayChange ? [{ icon: 'trash', name: t.actions.trash, title: t.actions.trashLong, run: trash } as Button] : [])
  ]);

  function keys(event: KeyboardEvent) {
    if (event.altKey || document.querySelector('dialog[open]')) return;
    if (event.target instanceof Element && event.target.closest('input, textarea, select')) return;
    if (event.key === 'a' && (event.ctrlKey || event.metaKey)) {
      event.preventDefault();
      chosen.all();
    } else if (!chosen.count || event.ctrlKey || event.metaKey) return;
    else if (event.key === 'Escape') chosen.clear();
    else if (event.key === 'Delete' && mayChange && !isTrash(list.question)) void trash();
  }
</script>

<svelte:window onkeydown={keys} />

{#if chosen.count}
  <div class="picked" role="toolbar" aria-label={t.actions.chosen}>
    <button class="square" type="button" aria-label={t.actions.clear} title={t.actions.clear} onclick={() => chosen.clear()}><Icon name="close" /></button>
    <strong aria-live="polite">{t.actions.count(t.photos.count(chosen.count))}</strong>
    {#if !chosen.everything && list.total > chosen.count}
      <button class="all" type="button" onclick={() => chosen.all()}>{t.actions.all(list.total.toLocaleString(locale))}</button>
    {/if}
    <div class="actions">
      {#each buttons as { icon, name, title, run: start } (icon)}
        <button type="button" {title} aria-label={title} disabled={busy} onclick={start}><Icon name={icon} /><span>{name}</span></button>
      {/each}
    </div>
  </div>
{/if}
{#if asking}
  <Asking
    question={asking} {list} target={chosen} count={chosen.count} photos={chosen.known()}
    onclose={(done) => { asking = undefined; if (done) chosen.clear(); }}
  />
{/if}

<style>
  .picked {
    position: fixed;
    inset: 0 0 auto var(--side);
    z-index: 6;
    display: flex;
    align-items: center;
    height: var(--bar);
    padding: 0 16px 0 8px;
    gap: 4px;
    color: var(--on-thistle);
    background: var(--thistle);
  }

  strong {
    margin-left: 6px;
    font: 600 22px/1 var(--title);
    white-space: nowrap;
  }

  button {
    display: flex;
    align-items: center;
    justify-content: center;
    min-width: 44px;
    min-height: 44px;
    padding: 0 12px;
    gap: 8px;
    border-radius: 8px;
    white-space: nowrap;
  }

  button:hover {
    background: color-mix(in srgb, currentColor 16%, transparent);
  }

  button:disabled {
    opacity: 0.6;
  }

  button:focus-visible {
    outline-color: currentColor;
    outline-offset: -3px;
  }

  .square {
    padding: 0;
  }

  .all {
    margin-left: 6px;
    text-decoration: underline;
    text-underline-offset: 3px;
  }

  .actions {
    display: flex;
    margin-left: auto;
    gap: 2px;
  }

  @media (max-width: 1380px) {
    .actions button {
      padding: 0;
    }

    .actions span {
      display: none;
    }
  }

  @media (max-width: 700px) {
    .picked {
      padding: 0 4px;
    }

    .all {
      margin-left: auto;
    }

    /* Over the navigation */
    .actions {
      position: fixed;
      inset: auto 0 0;
      z-index: 6;
      justify-content: space-around;
      height: calc(63px + env(safe-area-inset-bottom));
      padding-bottom: env(safe-area-inset-bottom);
      background: var(--thistle);
    }

    .actions button {
      flex: 1;
      min-height: 62px;
    }
  }
</style>
