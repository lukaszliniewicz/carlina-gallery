<script lang="ts">
  import FolderChoice from './FolderChoice.svelte';
  import FromDisk from './FromDisk.svelte';
  import MayChange from './MayChange.svelte';
  import type { ConnectorAccount } from './auth';
  import { describeSource, momentOf } from './source-status';
  import { listFailedPhotos, removeSource, retryFailedPhotos, scanSource, type FailedPhoto, type LocalSourceRoot, type SourceBinding, type SourcePermissions } from './sources';
  import TellNextcloud from './TellNextcloud.svelte';
  import { t } from './text';
  import Dialog from './ui/Dialog.svelte';
  import Icon from './ui/Icon.svelte';

  let { source, permissions, accounts, roots, csrfToken, severalLibraries, onchanged, onremoved }: {
    source: SourceBinding;
    permissions: SourcePermissions;
    /** The Nextcloud accounts of the person who is signed in, or nothing if the gallery uses no Nextcloud */
    accounts?: ConnectorAccount[];
    /** The folders of the server that an administrator may choose from */
    roots: LocalSourceRoot[];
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
  // The gallery begins at once, and nobody hears when it has tried in vain.
  $effect(() => {
    if (!asked) return;
    const ends = setTimeout(() => (asked = false), 30_000);
    return () => clearTimeout(ends);
  });
  let changedOver = $state(false);
  // Whoever reads it from the disk can stop that, also when the server has no folders to choose from any more.
  const usesDisk = $derived(permissions.canUseDisk && (roots.length > 0 || (source.kind === 'nextcloud_dav' && Boolean(source.disk_copy))));

  const id = $props.id();
  const status = $derived(source.status);
  const folder = $derived(describeSource(source));
  const activity = $derived.by(() => {
    if (status.checking) {
      const left = status.checking.folders_left;
      return left > 1 ? t.sources.lookingLeft(left) : t.sources.looking;
    }
    if (!status.checked_at) return t.sources.looksSoon;
    const looked = t.sources.looked(momentOf(status.checked_at));
    return status.changes_after_seconds === undefined ? looked : `${looked}. ${t.sources.notices(status.changes_after_seconds)}.`;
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

  const look = () => run(t.sources.lookProblem, async () => {
    await scanSource(source.id, csrfToken);
    asked = true;
    onchanged();
  });

  const retry = () => run(t.sources.retryProblem, async () => {
    await retryFailedPhotos(source.id, csrfToken);
    failed = null;
    onchanged();
  });

  function toggleFailed() {
    if (failed) {
      failed = null;
      return;
    }
    void run(t.sources.failedProblem, async () => {
      failed = (await listFailedPhotos(source.id)).failed;
    });
  }

  function remove() {
    removing = false;
    void run(t.sources.removeProblem, async () => {
      await removeSource(source.id, csrfToken);
      onremoved();
    });
  }
</script>

<li aria-labelledby={`${id}-name`}>
  <header>
    <div>
      <h2 id={`${id}-name`}>{folder.name}</h2>
      <p>{severalLibraries ? t.sources.placeFor(folder.place, source.library_name) : folder.place}</p>
    </div>
    <div class="actions">
      {#if permissions.canScan && !status.paused}<button class="secondary-action" type="button" onclick={look} disabled={busy || status.checking !== undefined}>{t.sources.look}</button>{/if}
      {#if permissions.canRevoke}<button class="quiet-action" type="button" onclick={() => (removing = true)} disabled={busy}>{t.sources.remove}</button>{/if}
    </div>
  </header>

  {#if status.paused}
    <div class="notice" role="status">
      <strong>{t.sources.paused}</strong>
      <p>{t.sources.pausedHelp} {t.sources.photosStay}</p>
    </div>
  {:else if status.unavailable}
    <div class="notice" role="status">
      <strong>{t.sources.unavailableSince(momentOf(status.unavailable.since))}</strong>
      <p>{t.sources.unavailable[status.unavailable.reason] ?? t.sources.unavailableOther} {t.sources.photosStay} {asked ? t.sources.triesNow : ''}</p>
    </div>
  {/if}

  <p class="numbers">
    <strong>{t.sources.photos(status.photos)}</strong>
    {#if status.waiting}<span>{t.sources.waiting(status.waiting)}</span>{/if}
    {#if status.failed && source.yours}
      <button class="text-action" type="button" onclick={toggleFailed} aria-expanded={failed !== null} disabled={busy}>{t.sources.failed(status.failed)}</button>
    {:else if status.failed}<span>{t.sources.failed(status.failed)}</span>{/if}
  </p>
  {#if !status.unavailable && !status.paused}<p>{activity}</p>{/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}

  {#if failed}
    <div class="failed">
      {#if failed.length === 0}
        <p>{t.sources.failedNone}</p>
      {:else}
        <ul>
          {#each failed as photo (photo.id)}<li><strong>{photo.path}</strong> {t.sources.failures[photo.reason] ?? t.sources.failureOther}</li>{/each}
        </ul>
        {#if failed.length < status.failed}<p>{t.sources.failedLast(failed.length)}</p>{/if}
        <button class="secondary-action" type="button" onclick={retry} disabled={busy}>{t.sources.retry}</button>
      {/if}
    </div>
  {/if}

  {#if status.skipped?.length}
    <details>
      <summary><Icon name="right" />{t.sources.leftOut}</summary>
      <ul>
        {#each status.skipped as entry (entry.reason)}
          {@const examples = entry.examples.filter((name) => name !== '')}
          <li>
            {(t.sources.skipped[entry.reason] ?? t.sources.skippedOther)(entry.count)}
            {#if examples.length}<small>{t.sources.examples(examples.join(', '), entry.count <= examples.length)}</small>{/if}
          </li>
        {/each}
      </ul>
    </details>
  {/if}
  {#if source.state !== 'revoked' && permissions.canManageSelection}
    <details bind:open={choosing}>
      <summary><Icon name="right" />{t.folderChoice.title}</summary>
      {#if status.unavailable}<p>{t.sources.chooseLater}</p>
      {:else if choosing}<FolderChoice {source} name={folder.name} {csrfToken} {onchanged} />{/if}
    </details>
  {/if}
  {#if source.state !== 'revoked' && (permissions.canManageSelection || usesDisk)}
    <details>
      <summary><Icon name="right" />{t.mayChange.title}</summary>
      {#if source.kind === 'local_readonly'}
        {#if changedOver}<p class="form-message success" role="status">{t.fromDisk.done}</p>{/if}
        <MayChange {source} name={folder.name} {csrfToken} {onchanged} />
        {#if source.may_change && (accounts || source.nextcloud_folder)}<TellNextcloud {source} name={folder.name} accounts={accounts ?? []} {csrfToken} {onchanged} />{/if}
      {:else}
        {#if permissions.canManageSelection}<p>{t.mayChange.inNextcloud}</p>{/if}
        {#if usesDisk}<FromDisk {source} name={folder.name} {roots} {csrfToken} {onchanged} onchangedover={() => { changedOver = true; onchanged(); }} />{/if}
      {/if}
    </details>
  {/if}
</li>
{#if removing}
  <Dialog title={t.sources.removeQuestion(folder.name, source.library_name)} onclose={() => (removing = false)}>
    <p>{t.sources.removeHelp}</p>
    <div class="actions">
      <button class="danger-action" type="button" onclick={remove}>{t.sources.remove}</button>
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

  details > .form-message {
    margin-bottom: 14px;
  }

  details > ul {
    padding: 0 0 8px;
  }
</style>
