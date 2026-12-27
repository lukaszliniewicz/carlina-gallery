<script lang="ts">
  import { onDestroy, tick } from 'svelte';
  import { APIError } from './auth';
  import {
    browseNextcloudDirectories,
    continueNextcloudDirectories,
    type NextcloudDirectoryListing
  } from './sources';

  let {
    connectorID,
    connectorLabel = 'Connected Nextcloud account',
    csrfToken,
    path = $bindable('/Photos'),
    disabled = false
  }: {
    connectorID: string;
    connectorLabel?: string;
    csrfToken: string;
    path?: string;
    disabled?: boolean;
  } = $props();

  let dialog = $state<HTMLDialogElement>();
  let browseButton = $state<HTMLButtonElement>();
  let pathInput = $state<HTMLInputElement>();
  let closeButton = $state<HTMLButtonElement>();
  let listing = $state<NextcloudDirectoryListing | null>(null);
  let loading = $state(false);
  let errorMessage = $state('');
  let statusMessage = $state('');
  let requestedPath = $state('');
  let navigationHistory = $state<string[]>([]);
  let paginationError = $state(false);
  let browseTooLarge = $state(false);
  let requestVersion = 0;
  let requestController: AbortController | null = null;
  let propsInitialized = false;
  let rootPathInitialized = false;
  let observedRootPath = '';

  const parentPath = $derived(listing ? directoryParent(listing.path) : '');
  const breadcrumbs = $derived(listing ? directoryBreadcrumbs(listing.path) : []);

  // Connector, session token, and disabled-state changes invalidate any
  // in-flight response. No folder from the old account is allowed to remain
  // visible while the source form is changing.
  $effect(() => {
    void connectorID;
    void connectorLabel;
    void csrfToken;
    void disabled;
    if (!propsInitialized) {
      propsInitialized = true;
      return;
    }
    invalidateListing();
    closeModal(false);
  });

  // A typed root edit is a new browsing scope. Keep the dialog open so the
  // user can browse the replacement path, but clear all old-page cursors and
  // abort the request that belongs to the previous root.
  $effect(() => {
    const currentRootPath = path;
    if (!rootPathInitialized) {
      rootPathInitialized = true;
      observedRootPath = currentRootPath;
      return;
    }
    if (currentRootPath !== observedRootPath) {
      observedRootPath = currentRootPath;
      invalidateListing();
    }
  });

  onDestroy(() => {
    requestVersion += 1;
    requestController?.abort();
  });

  function directoryParent(value: string) {
    if (value === '/') return '';
    const normalized = value.length > 1 && value.endsWith('/') ? value.slice(0, -1) : value;
    const separator = normalized.lastIndexOf('/');
    return separator <= 0 ? '/' : normalized.slice(0, separator);
  }

  function directoryBreadcrumbs(value: string) {
    const normalized = value === '' ? '/' : value;
    if (normalized === '/') return [{ label: 'Root', path: '/' }];
    const segments = normalized.split('/').filter(Boolean);
    return [
      { label: 'Root', path: '/' },
      ...segments.map((segment, index) => ({
        label: segment,
        path: `/${segments.slice(0, index + 1).join('/')}`
      }))
    ];
  }

  function browseError(error: unknown) {
    if (!(error instanceof APIError)) return 'Folders could not be loaded. Try again.';
    if (error.status === 400) return 'That folder path was not accepted.';
    if (error.status === 401) return 'Your session has expired. Sign in again before browsing folders.';
    if (error.status === 403) return 'This connected account cannot browse that folder.';
    if (error.status === 404) return 'That folder no longer exists or is not accessible.';
    if (error.status === 503) return 'Nextcloud is temporarily unavailable. Try again shortly.';
    return 'Folders could not be loaded. Try again.';
  }

  function invalidateListing(clearStatus = true) {
    requestVersion += 1;
    requestController?.abort();
    requestController = null;
    listing = null;
    loading = false;
    errorMessage = '';
    requestedPath = '';
    navigationHistory = [];
    paginationError = false;
    browseTooLarge = false;
    if (clearStatus) statusMessage = '';
  }

  async function browse(
    requested: string,
    navigation: 'start' | 'push' | 'replace' = 'replace'
  ) {
    const normalized = requested.trim();
    if (!connectorID || !normalized || loading || disabled) {
      if (!normalized) errorMessage = 'Enter a folder path before browsing.';
      return;
    }
    const version = ++requestVersion;
    const controller = new AbortController();
    requestController = controller;
    const previousPath = listing?.path;
    requestedPath = normalized;
    loading = true;
    listing = null;
    errorMessage = '';
    paginationError = false;
    browseTooLarge = false;
    statusMessage = '';
    try {
      const result = await browseNextcloudDirectories(connectorID, normalized, csrfToken, fetch, {
        signal: controller.signal
      });
      if (version !== requestVersion || disabled || !connectorID) return;
      if (navigation === 'start') navigationHistory = [];
      else if (navigation === 'push' && previousPath && previousPath !== result.path) {
        navigationHistory = [...navigationHistory, previousPath];
      }
      listing = result;
      statusMessage = `${result.directories.length} folder${result.directories.length === 1 ? '' : 's'} on this page loaded.`;
    } catch (error) {
      if (version !== requestVersion) return;
      if (error instanceof APIError && error.status === 413) {
        browseTooLarge = true;
        statusMessage = 'This folder is too large to browse safely. Type a known path instead.';
      } else {
        errorMessage = browseError(error);
      }
    } finally {
      if (version === requestVersion) loading = false;
      if (requestController === controller) requestController = null;
    }
  }

  async function browseCursor(cursor: string) {
    if (!listing || !cursor || loading || disabled) return;
    const version = ++requestVersion;
    const controller = new AbortController();
    requestController = controller;
    loading = true;
    errorMessage = '';
    paginationError = false;
    browseTooLarge = false;
    statusMessage = '';
    try {
      const result = await continueNextcloudDirectories(connectorID, cursor, csrfToken, fetch, {
        signal: controller.signal
      });
      if (version !== requestVersion || disabled || !connectorID) return;
      if (result.path !== listing.path) return;
      listing = result;
      statusMessage = `${result.directories.length} folder${result.directories.length === 1 ? '' : 's'} on this page loaded.`;
    } catch (error) {
      if (version !== requestVersion) return;
      if (error instanceof APIError && error.status === 410) {
        paginationError = true;
        statusMessage = 'This folder page expired. Refresh the folder to start a new listing.';
      } else if (error instanceof APIError && error.status === 413) {
        browseTooLarge = true;
        statusMessage = 'This folder is too large to browse safely. Type a known path instead.';
      } else {
        errorMessage = browseError(error);
      }
    } finally {
      if (version === requestVersion) loading = false;
      if (requestController === controller) requestController = null;
    }
  }

  function openModal() {
    if (disabled || !connectorID || !dialog || dialog.open) return;
    invalidateListing();
    dialog.showModal();
    void tick().then(() => closeButton?.focus({ preventScroll: true }));
    void browse(path.trim() || '/', 'start');
  }

  function closeModal(returnFocus = true) {
    invalidateListing(false);
    if (dialog?.open) dialog.close();
    if (returnFocus) void tick().then(() => browseButton?.focus({ preventScroll: true }));
  }

  function handleCancel(event: Event) {
    event.preventDefault();
    closeModal();
  }

  function handleDialogClick(event: MouseEvent) {
    if (event.target === event.currentTarget) closeModal();
  }

  function focusableElements() {
    if (!dialog) return [] as HTMLElement[];
    return [...dialog.querySelectorAll<HTMLElement>(
      'button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), a[href], [tabindex]:not([tabindex="-1"])'
    )];
  }

  function handleKeydown(event: KeyboardEvent) {
    if (!dialog || event.defaultPrevented) return;
    const nestedDialog = event.target instanceof Element ? event.target.closest('dialog') : null;
    if (nestedDialog && nestedDialog !== dialog) return;
    if (event.key === 'Escape') {
      event.preventDefault();
      closeModal();
      return;
    }
    if (event.key !== 'Tab') return;
    const focusables = focusableElements();
    if (!focusables.length) {
      event.preventDefault();
      dialog.focus();
      return;
    }
    const first = focusables[0];
    const last = focusables[focusables.length - 1];
    if (event.shiftKey && document.activeElement === first) {
      event.preventDefault();
      last.focus();
    } else if (!event.shiftKey && document.activeElement === last) {
      event.preventDefault();
      first.focus();
    }
  }

  function goBack() {
    if (loading || navigationHistory.length === 0) return;
    const previous = navigationHistory[navigationHistory.length - 1];
    navigationHistory = navigationHistory.slice(0, -1);
    void browse(previous, 'replace');
  }

  function goUp() {
    if (!parentPath || loading) return;
    void browse(parentPath, 'push');
  }

  function goToBreadcrumb(breadcrumbPath: string) {
    if (loading || breadcrumbPath === listing?.path) return;
    void browse(breadcrumbPath, 'start');
  }

  function retry() {
    if (loading || !requestedPath) return;
    void browse(requestedPath, 'replace');
  }

  function refreshFolder() {
    if (loading || !requestedPath) return;
    void browse(requestedPath, 'start');
  }

  function closeAndTypePath() {
    invalidateListing(false);
    if (dialog?.open) dialog.close();
    void tick().then(() => pathInput?.focus({ preventScroll: true }));
  }

  function selectCurrentFolder() {
    if (!listing) return;
    path = listing.path;
    statusMessage = 'Folder selected. It will be checked again when you authorize the source.';
    closeModal();
  }

  function useTypedPath() {
    const requested = path.trim();
    if (!requested) {
      errorMessage = 'Enter a folder path before using it.';
      return;
    }
    path = requested;
    errorMessage = '';
    statusMessage = 'Typed path selected. It will be checked again when you authorize the source.';
  }
</script>

<section class="source-path directory-picker" aria-label="Choose a Nextcloud source folder">
  <label for="nextcloud-source-root">
    <span>Nextcloud root path</span>
    <input
      id="nextcloud-source-root"
      bind:this={pathInput}
      name="source_root"
      bind:value={path}
      required
      maxlength="2048"
      placeholder="/Photos"
      autocomplete="off"
      disabled={disabled}
      aria-describedby="nextcloud-source-root-help"
    />
  </label>
  <p id="nextcloud-source-root-help" class="directory-picker-help">
    Type a known path, or browse the connected account to choose a folder.
  </p>

  <div class="directory-picker-actions">
    <button
      bind:this={browseButton}
      class="secondary-action"
      type="button"
      onclick={openModal}
      disabled={disabled || loading || !connectorID}
    >
      Browse folder
    </button>
    <button class="quiet-action" type="button" onclick={useTypedPath} disabled={disabled}>
      Use typed path
    </button>
  </div>

  {#if errorMessage && !dialog?.open}
    <p class="directory-picker-message error" role="alert">{errorMessage}</p>
  {/if}
  {#if statusMessage}
    <p class="directory-picker-message success" role="status">{statusMessage}</p>
  {/if}
</section>

<dialog
  bind:this={dialog}
  class="directory-picker-dialog"
  aria-modal="true"
  aria-labelledby="nextcloud-directory-picker-title"
  aria-describedby="nextcloud-directory-picker-description"
  onclick={handleDialogClick}
  oncancel={handleCancel}
  onkeydown={handleKeydown}
>
  <section class="directory-picker-panel" role="group" aria-label="Choose a Nextcloud folder" aria-busy={loading}>
    <header class="directory-picker-dialog-heading">
      <div>
        <span class="eyebrow">Folder browser</span>
        <h2 id="nextcloud-directory-picker-title">Choose a Nextcloud folder</h2>
        <p id="nextcloud-directory-picker-description">
          Browse immediate subfolders, then select the folder currently open. This does not authorize the source until you submit the form.
        </p>
      </div>
      <button bind:this={closeButton} class="quiet-action" type="button" onclick={() => closeModal()}>Close</button>
    </header>

    <p class="directory-provider" aria-label="Current provider">{connectorLabel}</p>

    {#if browseTooLarge}
      <div class="directory-picker-message error" role="alert">
        <p>This folder is too large to browse safely. Type a known path above or choose a narrower folder.</p>
        <button class="secondary-action" type="button" onclick={closeAndTypePath}>
          Close and type path
        </button>
      </div>
    {:else if errorMessage}
      <div class="directory-picker-message error" role="alert">
        <p>{errorMessage}</p>
        <button class="secondary-action" type="button" onclick={retry} disabled={loading || !requestedPath}>
          {loading ? 'Loading…' : 'Try again'}
        </button>
      </div>
    {:else if loading && !listing}
      <p class="directory-picker-message" role="status">Loading folders…</p>
    {/if}

    {#if paginationError}
      <div class="directory-picker-message error" role="alert">
        <p>This folder page is no longer available.</p>
        <button class="secondary-action" type="button" onclick={refreshFolder} disabled={loading || !requestedPath}>
          Refresh this folder
        </button>
      </div>
    {/if}

    {#if listing}
      <nav class="directory-breadcrumbs" aria-label="Folder breadcrumbs">
        {#each breadcrumbs as breadcrumb, index (breadcrumb.path)}
          {#if index > 0}<span aria-hidden="true">/</span>{/if}
          {#if breadcrumb.path === listing.path}
            <span aria-current="page">{breadcrumb.label}</span>
          {:else}
            <button type="button" onclick={() => goToBreadcrumb(breadcrumb.path)} disabled={loading}>
              {breadcrumb.label}
            </button>
          {/if}
        {/each}
      </nav>

      <div class="directory-browser-heading">
        <div>
          <strong>Current folder</strong>
          <small>{listing.directories.length} folder{listing.directories.length === 1 ? '' : 's'} on this page</small>
        </div>
        <div class="directory-picker-actions">
          <button class="quiet-action" type="button" onclick={goBack} disabled={loading || navigationHistory.length === 0}>
            Back
          </button>
          <button class="quiet-action" type="button" onclick={goUp} disabled={loading || !parentPath}>
            Up
          </button>
          <button class="primary-action" type="button" onclick={selectCurrentFolder} disabled={loading}>
            Select current folder
          </button>
        </div>
      </div>

      {#if listing.directories.length === 0}
        <p class="directory-empty">No immediate subfolders are available here.</p>
      {:else}
        <ul class="directory-list" aria-label="Immediate subfolders">
          {#each listing.directories as directory (directory.path)}
            <li>
              <button class="directory-open" type="button" onclick={() => void browse(directory.path, 'push')} disabled={loading}>
                {directory.name}
              </button>
              <span class="directory-action-hint">Open folder</span>
            </li>
          {/each}
        </ul>
      {/if}
      {#if listing.next_cursor || listing.previous_cursor}
        <nav class="directory-pagination" aria-label="Folder pages">
          <button class="quiet-action" type="button" onclick={() => void browseCursor(listing?.previous_cursor ?? '')} disabled={loading || paginationError || !listing.previous_cursor}>
            Previous
          </button>
          {#if listing.next_cursor}
            <span role="status">More folders available</span>
          {/if}
          <button class="quiet-action" type="button" onclick={() => void browseCursor(listing?.next_cursor ?? '')} disabled={loading || paginationError || !listing.next_cursor}>
            Next
          </button>
        </nav>
      {/if}
    {/if}
  </section>
</dialog>

<style>
  .directory-picker { display: grid; gap: 8px; min-width: 0; }
  .directory-picker > label { display: grid; gap: 6px; color: var(--ink-soft); font-size: 9px; font-weight: 700; }
  .directory-picker-help, .directory-picker-message, .directory-empty { margin: 0; font-size: 9px; line-height: 1.45; }
  .directory-picker-help, .directory-empty { color: var(--ink-faint); }
  .directory-picker-actions, .directory-browser-heading, .directory-pagination, .directory-list li { display: flex; align-items: center; gap: 8px; }
  .directory-picker-actions { flex-wrap: wrap; }
  .directory-picker-actions button { min-height: 31px; padding-inline: 9px; border: 1px solid var(--line); border-radius: 7px; }
  .directory-picker-message.success { color: var(--green); }
  .directory-picker-message.error { color: var(--danger); }
  .directory-picker-message.error p { margin: 0 0 8px; }
  .directory-picker-dialog { width: min(680px, calc(100vw - 32px)); max-width: 680px; max-height: calc(100vh - 32px); padding: 0; border: 1px solid var(--line); border-radius: 14px; color: var(--ink); background: var(--paper); box-shadow: 0 24px 80px rgb(0 0 0 / 42%); }
  .directory-picker-dialog::backdrop { background: rgb(10 8 12 / 68%); }
  .directory-picker-panel { display: grid; gap: 14px; max-height: calc(100vh - 32px); overflow: hidden; padding: 22px; }
  .directory-picker-dialog-heading { display: flex; align-items: flex-start; justify-content: space-between; gap: 16px; }
  .directory-picker-dialog-heading > div:first-child { display: grid; gap: 5px; min-width: 0; }
  .directory-picker-dialog-heading h2 { margin: 0; font-size: 23px; }
  .directory-picker-dialog-heading p { max-width: 560px; margin: 0; color: var(--ink-soft); font-size: 10px; line-height: 1.5; }
  .directory-provider { margin: 0; color: var(--ink-soft); font-size: 10px; font-weight: 700; }
  .directory-breadcrumbs { display: flex; flex-wrap: wrap; align-items: center; gap: 5px; min-height: 31px; padding: 6px 8px; border: 1px solid var(--line); border-radius: 7px; color: var(--ink-soft); font-size: 10px; }
  .directory-breadcrumbs button { padding: 2px; border: 0; color: var(--purple-deep); background: transparent; cursor: pointer; font: inherit; font-weight: 700; }
  .directory-breadcrumbs button:hover { text-decoration: underline; }
  .directory-browser-heading { justify-content: space-between; align-items: flex-start; }
  .directory-browser-heading > div:first-child { display: grid; gap: 3px; min-width: 0; }
  .directory-browser-heading strong { font-size: 12px; }
  .directory-browser-heading small { color: var(--ink-faint); font-size: 9px; }
  .directory-list { display: grid; gap: 4px; max-height: min(46vh, 420px); margin: 0; padding: 0 4px 0 0; overflow: auto; list-style: none; }
  .directory-list li { justify-content: space-between; min-width: 0; padding: 7px 8px; border-bottom: 1px solid var(--line); }
  .directory-list li:last-child { border-bottom: 0; }
  .directory-open { min-width: 0; overflow: hidden; border: 0; color: var(--purple-deep); background: transparent; cursor: pointer; font: inherit; font-size: 11px; font-weight: 700; text-align: left; text-overflow: ellipsis; white-space: nowrap; }
  .directory-open:hover { text-decoration: underline; }
  .directory-action-hint { flex: 0 0 auto; color: var(--ink-faint); font-size: 9px; }
  .directory-pagination { justify-content: space-between; flex-wrap: wrap; color: var(--ink-faint); font-size: 9px; }
  .directory-picker-dialog button:focus-visible { outline: 2px solid var(--purple); outline-offset: 2px; }
  @media (max-width: 620px) {
    .directory-picker-panel { padding: 16px; }
    .directory-picker-dialog-heading, .directory-browser-heading { display: grid; }
    .directory-browser-heading .directory-picker-actions { justify-content: flex-start; }
  }
</style>
