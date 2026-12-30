<!-- Belongs to every page of the gallery: takes files that somebody drops, and shows how far the uploads are. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import UploadDialog from './UploadDialog.svelte';
  import { uploads } from './uploads.svelte';
  import { addressOf } from '../search/labels';

  const { all, done, failed, busy, asking } = $derived(uploads);
  const may = $derived(session.config?.browser_upload_enabled && session.current?.memberships.some(({ role }) => role !== 'viewer'));
  const share = $derived(all.length ? all.reduce((sum, { state, share }) => sum + (state === 'waiting' ? 0 : state === 'sending' ? share : 1), 0) / all.length : 0);
  let over = $state(false);

  // Before the window is drawn, because it may still be open with what somebody else has chosen.
  $effect.pre(() => {
    const person = session.current?.user.id;
    if (person) untrack(() => uploads.belongTo(person));
  });

  const holdsFiles = ({ dataTransfer }: DragEvent) => may && dataTransfer?.types.includes('Files');

  function take(event: Event, given?: DataTransfer | null) {
    over = false;
    const files = [...(given?.files ?? [])];
    if (!may || !files.length) return;
    event.preventDefault();
    uploads.asking = { destination: uploads.here, ...asking, files };
  }
</script>

<svelte:window
  ondragover={(event) => { if (holdsFiles(event)) { event.preventDefault(); over = !asking; } }}
  ondragleave={({ relatedTarget }) => { if (!relatedTarget) over = false; }}
  ondrop={(event) => take(event, event.dataTransfer)}
  onpaste={(event) => take(event, event.clipboardData)}
  onbeforeunload={(event) => { if (busy) event.preventDefault(); }}
/>

{#if over}<div class="over"><p>{t.uploads.letGo}</p></div>{/if}
{#if asking}{#key asking}<UploadDialog {...asking} />{/key}{/if}
{#if all.length}
  <section aria-label={t.uploads.progress}>
    <div class="line">
      <b role="status">{busy ? t.uploads.under(done, all.length) : failed.length ? t.uploads.partly(done, all.length) : t.uploads.finished(done)}</b>
      {#if !busy && done}<a href={addressOf('/', uploads.days.map((day) => ['added', day]))}>{t.uploads.show}</a>{/if}
      {#if busy}<button type="button" onclick={() => uploads.stop()}>{t.uploads.stop}</button>
      {:else}<button class="close" type="button" aria-label={t.common.close} onclick={() => uploads.clear()}><Icon name="close" /></button>{/if}
    </div>
    {#if busy}<progress value={share} aria-label={t.uploads.progress}></progress>{/if}
    {#if failed.length}
      <ul>
        {#each failed.slice(0, 50) as upload (upload.key)}<li><b>{upload.file.name}</b> {t.uploads.problems[upload.problem ?? 'unknown']}</li>{/each}
      </ul>
      {#if !busy && uploads.unfinished.length}<button type="button" onclick={() => uploads.again()}>{t.common.tryAgain}</button>{/if}
    {/if}
  </section>
{/if}

<style>
  .over {
    position: fixed;
    inset: 0;
    z-index: 40;
    display: grid;
    color: var(--on-thistle);
    background: color-mix(in srgb, var(--thistle) 82%, transparent);
    font: 600 28px/1.3 var(--title);
    pointer-events: none;
    place-items: center;
  }

  section {
    position: fixed;
    right: 20px;
    bottom: 20px;
    z-index: 20;
    width: min(360px, calc(100vw - 24px));
    padding: 6px 6px 6px 16px;
    border-radius: 10px;
    background: var(--ground);
    box-shadow: 0 0 0 1px var(--line), var(--shade);
  }

  .line {
    display: flex;
    align-items: center;
    justify-content: space-between;
    min-height: 44px;
    gap: 8px;
  }

  button {
    min-width: 44px;
    min-height: 44px;
    padding: 0 12px;
    border-radius: 8px;
    font-weight: 600;
    text-decoration: underline;
    text-underline-offset: 3px;
  }

  button:hover {
    background: var(--press);
  }

  .close {
    display: grid;
    padding: 0;
    place-items: center;
  }

  section > button {
    margin-left: -12px;
  }

  progress {
    display: block;
    width: calc(100% - 10px);
    height: 6px;
    margin: 2px 0 10px;
    accent-color: var(--thistle);
  }

  ul {
    max-height: 30dvh;
    margin: 0;
    padding: 0 10px 6px 0;
    overflow-y: auto;
    list-style: none;
  }

  li {
    padding: 6px 0;
    font-size: 15px;
    overflow-wrap: anywhere;
  }

  li b {
    display: block;
  }

  @media (max-width: 700px) {
    section {
      right: 12px;
      bottom: calc(76px + env(safe-area-inset-bottom));
    }
  }
</style>
