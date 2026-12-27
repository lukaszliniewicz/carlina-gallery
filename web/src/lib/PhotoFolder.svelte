<script lang="ts">
  import SourceConfigurationEditor from './SourceConfigurationEditor.svelte';
  import { describeSource, moment, photos, whatIsSkipped, whyFailed, whyUnavailable } from './source-status';
  import { listFailedPhotos, removeSource, retryFailedPhotos, scanSource, type FailedPhoto, type SourceBinding, type SourcePermissions } from './sources';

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
    if (!confirm(`Remove ${folder.name} from ${source.library_name}? Its photos disappear from the gallery. The files stay as they are.`)) return;
    void run('The folder could not be removed.', async () => {
      await removeSource(source.id, csrfToken);
      onremoved();
    });
  }
</script>

<li aria-labelledby={`${id}-name`}>
  <header>
    <div>
      <h3 id={`${id}-name`}>{folder.name}</h3>
      <p>{folder.place}{severalLibraries ? `, for ${source.library_name}` : ''}</p>
    </div>
    <div class="actions">
      {#if permissions.canScan}<button class="secondary-action" type="button" onclick={look} disabled={busy || status.checking !== undefined}>Look now</button>{/if}
      {#if permissions.canRevoke}<button class="quiet-action" type="button" onclick={remove} disabled={busy}>Remove</button>{/if}
    </div>
  </header>

  {#if status.unavailable}
    <div class="notice" role="status">
      <strong>Not available since {moment(status.unavailable.since).replace(/^on /, '')}</strong>
      <p>{whyUnavailable(status.unavailable.reason)} The photos that are already here stay visible.</p>
    </div>
  {/if}

  <p class="numbers">
    <strong>{photos(status.photos)}</strong>
    {#if status.waiting}<span>{status.waiting.toLocaleString('en-GB')} on the way</span>{/if}
    {#if status.failed && source.yours}
      <button type="button" onclick={toggleFailed} aria-expanded={failed !== null} disabled={busy}>{status.failed.toLocaleString('en-GB')} could not be read</button>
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
      <summary>What is left out</summary>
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
      <summary>Choose what comes in</summary>
      {#if choosing}<SourceConfigurationEditor sourceID={source.id} {csrfToken} />{/if}
    </details>
  {/if}
</li>

<style>
  li[aria-labelledby] {
    display: grid;
    gap: 8px;
    padding: 20px 0;
    border-top: 1px solid var(--line);
  }

  header {
    display: flex;
    flex-wrap: wrap;
    gap: 10px 20px;
    align-items: start;
    justify-content: space-between;
  }

  h3 {
    margin: 0;
    font-size: 17px;
    font-weight: 600;
    overflow-wrap: anywhere;
  }

  p {
    margin: 0;
    color: var(--ink-soft);
    font-size: 14px;
    line-height: 1.5;
  }

  .actions {
    display: flex;
    gap: 8px;
  }

  .numbers {
    display: flex;
    flex-wrap: wrap;
    gap: 4px 16px;
    color: var(--ink);
  }

  .numbers button {
    padding: 0;
    border: 0;
    color: var(--purple-deep);
    background: none;
    font: inherit;
    font-weight: 600;
    text-decoration: underline;
    cursor: pointer;
  }

  .notice,
  .failed {
    padding: 14px 16px;
    border-radius: 8px;
    background: var(--paper-deep);
    font-size: 14px;
  }

  .notice p {
    color: var(--ink);
  }

  ul {
    display: grid;
    gap: 8px;
    margin: 0;
    padding: 0;
    font-size: 14px;
    line-height: 1.5;
    list-style: none;
  }

  .failed {
    display: grid;
    gap: 12px;
    justify-items: start;
  }

  .failed ul {
    max-height: 320px;
    overflow-y: auto;
  }

  .failed strong {
    font-weight: 600;
    overflow-wrap: anywhere;
  }

  small {
    display: block;
    color: var(--ink-soft);
    font-size: 13px;
    overflow-wrap: anywhere;
  }

  summary {
    padding: 8px 0;
    font-size: 14px;
    font-weight: 600;
    cursor: pointer;
  }

  details > ul {
    padding: 4px 0 8px;
  }
</style>
