<script lang="ts">
  import FolderChoice from './FolderChoice.svelte';
  import { describeSource, moment, photos, whatIsSkipped, whyFailed, whyUnavailable } from './source-status';
  import { listFailedPhotos, removeSource, retryFailedPhotos, scanSource, type FailedPhoto, type SourceBinding, type SourcePermissions } from './sources';
  import { t } from './text';
  import Dialog from './ui/Dialog.svelte';
  import Icon from './ui/Icon.svelte';

  let { source, permissions, csrfToken, severalLibraries, onchanged, onremoved }: {
    source: SourceBinding;
    permissions: SourcePermissions;
    csrfToken: string;
    severalLibraries: boolean;
    /** Something was asked for, so the numbers will change soon. */
    onchanged: () => void;
    onremoved: () => void;
  } = $props();

  let busy = $state(false);
  let problem = $state('');
  let failed = $state<FailedPhoto[] | null>(null);
  let choosing = $state(false);
  let removing = $state(false);
  /** Somebody has asked for a folder that was not available. */
  let asked = $state(false);

  const id = $props.id();
  const status = $derived(source.status);
  const folder = $derived(describeSource(source));
  const activity = $derived.by(() => {
    if (status.checking) {
      const left = status.checking.folders_left;
      return left > 1 ? `Looking for new photos, ${left.toLocaleString('en-GB')} folders to go` : 'Looking for new photos';
    }
    return status.checked_at ? `Last looked through ${moment(status.checked_at)}` : 'Carlina looks through it in a moment';
  });

  async function run(failure: string, action: () => Promise<void>) {
    if (busy) return;
    busy = true;
    problem = '';
    try {
      await action();
    } catch {
      problem = failure;
    } finally {
      busy = false;
    }
  }

  const look = () => run('Carlina cannot look through the folder at the moment.', async () => {
    await scanSource(source.id, csrfToken);
    asked = true;
    onchanged();
  });

  const retry = () => run('The photos could not be tried again. Wait a moment and repeat it.', async () => {
    await retryFailedPhotos(source.id, csrfToken);
    failed = null;
    onchanged();
  });

  function toggleFailed() {
    if (failed) {
      failed = null;
      return;
    }
    void run('The list could not be loaded. Try again.', async () => {
      failed = (await listFailedPhotos(source.id)).failed;
    });
  }

  function remove() {
    removing = false;
    void run('The folder could not be removed.', async () => {
      await removeSource(source.id, csrfToken);
      onremoved();
    });
  }
</script>

<li aria-labelledby={`${id}-name`}>
  <header>
    <div>
      <h2 id={`${id}-name`}>{folder.name}</h2>
      <p>{folder.place}{severalLibraries ? `, for ${source.library_name}` : ''}</p>
    </div>
    <div class="actions">
      {#if permissions.canScan}<button class="secondary-action" type="button" onclick={look} disabled={busy || status.checking !== undefined}>Look now</button>{/if}
      {#if permissions.canRevoke}<button class="quiet-action" type="button" onclick={() => (removing = true)} disabled={busy}>Remove</button>{/if}
    </div>
  </header>

  {#if status.unavailable}
    <div class="notice" role="status">
      <strong>Not available since {moment(status.unavailable.since).replace(/^on /, '')}</strong>
      <p>{whyUnavailable(status.unavailable.reason)} The photos that are already here stay visible.{#if asked} Carlina tries it again now.{/if}</p>
    </div>
  {/if}

  <p class="numbers">
    <strong>{photos(status.photos)}</strong>
    {#if status.waiting}<span>{status.waiting.toLocaleString('en-GB')} on the way</span>{/if}
    {#if status.failed && source.yours}
      <button class="text-action" type="button" onclick={toggleFailed} aria-expanded={failed !== null} disabled={busy}>{status.failed.toLocaleString('en-GB')} could not be read</button>
    {:else if status.failed}<span>{status.failed.toLocaleString('en-GB')} could not be read</span>{/if}
  </p>
  {#if !status.unavailable}<p>{activity}</p>{/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}

  {#if failed}
    <div class="failed">
      {#if failed.length === 0}
        <p>There are none left.</p>
      {:else}
        <ul>
          {#each failed as photo (photo.id)}<li><strong>{photo.path}</strong> {whyFailed(photo.reason)}</li>{/each}
        </ul>
        {#if failed.length < status.failed}<p>These are the last {failed.length}.</p>{/if}
        <button class="secondary-action" type="button" onclick={retry} disabled={busy}>Try them all again</button>
      {/if}
    </div>
  {/if}

  {#if status.skipped?.length}
    <details>
      <summary><Icon name="right" />What is left out</summary>
      <ul>
        {#each status.skipped as entry (entry.reason)}
          {@const examples = entry.examples.filter((name) => name !== '')}
          <li>{whatIsSkipped(entry.reason, entry.count)}{#if examples.length}<small>{entry.count > examples.length ? 'For example ' : ''}{examples.join(', ')}</small>{/if}</li>
        {/each}
      </ul>
    </details>
  {/if}
  {#if source.state !== 'revoked' && permissions.canManageSelection}
    <details bind:open={choosing}>
      <summary><Icon name="right" />{t.folderChoice.title}</summary>
      {#if status.unavailable}<p>You can choose folders as soon as it is available again.</p>
      {:else if choosing}<FolderChoice {source} name={folder.name} {csrfToken} {onchanged} />{/if}
    </details>
  {/if}
</li>
{#if removing}
  <Dialog title="Remove {folder.name} from {source.library_name}?" onclose={() => (removing = false)}>
    <p>Its photos disappear from the gallery, for everybody. The files stay as they are.</p>
    <div class="actions">
      <button class="danger-action" type="button" onclick={remove}>Remove</button>
      <button class="secondary-action" type="button" onclick={() => (removing = false)}>{t.common.cancel}</button>
    </div>
  </Dialog>
{/if}

<style>
  li[aria-labelledby] {
    display: grid;
    padding: 24px 0;
    gap: 10px;
    border-top: 1px solid var(--line);
  }

  header {
    display: flex;
    flex-wrap: wrap;
    align-items: start;
    justify-content: space-between;
    gap: 10px 20px;
  }

  h2 {
    font-size: 20px;
    overflow-wrap: anywhere;
  }

  header p,
  .numbers + p,
  small {
    color: var(--quiet);
  }

  .numbers {
    display: flex;
    flex-wrap: wrap;
    gap: 4px 16px;
  }

  .notice,
  .failed {
    display: grid;
    padding: 14px 16px;
    gap: 12px;
    justify-items: start;
    border-radius: 10px;
    background: var(--panel);
  }

  .notice {
    gap: 2px;
  }

  .failed .secondary-action {
    background: var(--ground);
  }

  ul {
    display: grid;
    margin: 0;
    padding: 0;
    gap: 8px;
    list-style: none;
  }

  .failed ul {
    max-height: 320px;
    overflow-y: auto;
  }

  .failed strong,
  small {
    overflow-wrap: anywhere;
  }

  small {
    display: block;
    font-size: 15px;
  }

  summary {
    display: flex;
    align-items: center;
    min-height: 44px;
    gap: 6px;
    font-weight: 600;
    cursor: pointer;
  }

  summary :global(svg) {
    width: 18px;
    color: var(--quiet);
  }

  [open] > summary :global(svg) {
    rotate: 90deg;
  }

  details > ul {
    padding: 0 0 8px;
  }
</style>
