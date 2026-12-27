<script lang="ts">
  import { onDestroy, tick } from 'svelte';
  import { APIError } from './auth';
  import { normalizeConfiguredLocalPath } from './configured-local-path';
  import {
    browseConfiguredLocalDirectories,
    continueConfiguredLocalDirectories,
    type ConfiguredLocalDirectoryListing
  } from './sources';

  let {
    rootID,
    rootLabel = 'Configured local root',
    csrfToken,
    path = $bindable('/'),
    disabled = false
  }: {
    rootID: string;
    rootLabel?: string;
    csrfToken: string;
    path?: string;
    disabled?: boolean;
  } = $props();

  let dialog = $state<HTMLDialogElement>();
  let browseButton = $state<HTMLButtonElement>();
  let closeButton = $state<HTMLButtonElement>();
  let pathInputElement = $state<HTMLInputElement>();
  let listing = $state<ConfiguredLocalDirectoryListing | null>(null);
  let pathInput = $state(path);
  let loading = $state(false);
  let errorMessage = $state('');
  let statusMessage = $state('');
  let requestedPath = $state('');
  let lastDirectoryPath = $state('');
  let navigationHistory = $state<string[]>([]);
  let requestGeneration = 0;
  let activeController: AbortController | null = null;
  let propsInitialized = false;

  const parentPath = $derived(listing ? directoryParent(listing.path) : '');
  const breadcrumbs = $derived(listing ? directoryBreadcrumbs(listing.path) : []);

  // A root, session, or disabled-state change invalidates the entire scoped
  // listing. The component never leaves a descendant from the old root visible
  // or applies it to the new root.
  $effect(() => {
    void rootID;
    void csrfToken;
    void disabled;
    if (!propsInitialized) {
      propsInitialized = true;
      return;
    }
    invalidateScope();
    path = '/';
    pathInput = '/';
    pathInputElement?.setCustomValidity('');
    closeModal(false);
  });

  // Keep the visible typed fallback aligned when the parent resets the
  // selected canonical path, without allowing draft text to leak into it.
  $effect(() => {
    const selectedPath = path;
    if (!dialog?.open) pathInput = selectedPath;
  });

  onDestroy(() => {
    requestGeneration += 1;
    activeController?.abort();
  });

  function normalizeLocalPath(value: string): string | null {
    return normalizeConfiguredLocalPath(value);
  }

  function directoryParent(value: string): string {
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

  function isAbortError(error: unknown): boolean {
    return error instanceof DOMException && error.name === 'AbortError';
  }

  function isStaleCursor(error: unknown): boolean {
    return error instanceof APIError && (error.code === 'source_directory_cursor_stale' || error.status === 410);
  }

  function browseError(error: unknown): string {
    if (!(error instanceof APIError)) return 'Folders could not be loaded. Try again.';
    if (isStaleCursor(error)) return 'This folder listing expired. Refresh the folder to continue.';
    if (error.code === 'source_directory_page_too_large' || error.status === 413) {
      return 'This folder has too many subfolders to list safely. Type a smaller folder within this configured root.';
    }
    if (error.status === 400) return 'That folder path was not accepted.';
    if (error.status === 401) return 'Your session has expired. Sign in again before browsing folders.';
    if (error.status === 403) return 'This configured root cannot be browsed by the current account.';
    if (error.status === 404) return 'That folder no longer exists or is not accessible.';
    if (error.status === 503) return 'Configured local folders are temporarily unavailable. Try again shortly.';
    return 'Folders could not be loaded. Try again.';
  }

  function invalidateScope(clearStatus = true) {
    requestGeneration += 1;
    activeController?.abort();
    activeController = null;
    listing = null;
    loading = false;
    errorMessage = '';
    requestedPath = '';
    lastDirectoryPath = '';
    navigationHistory = [];
    if (clearStatus) statusMessage = '';
  }

  async function loadPage(
    request: { path: string } | { cursor: string },
    navigation: 'start' | 'push' | 'replace' = 'replace'
  ) {
    if (!rootID || loading || disabled) return;
    const requested = 'path' in request ? normalizeLocalPath(request.path) : null;
    if ('path' in request && requested === null) {
      errorMessage = 'Use a canonical folder within this configured root, such as /2026/Summer.';
      return;
    }
    const version = ++requestGeneration;
    const rootAtRequest = rootID;
    const csrfAtRequest = csrfToken;
    const previousPath = listing?.path;
    const controller = new AbortController();
    activeController?.abort();
    activeController = controller;
    loading = true;
    errorMessage = '';
    statusMessage = '';
    if ('path' in request) {
      requestedPath = requested ?? '/';
      lastDirectoryPath = requested ?? '/';
      listing = null;
    } else {
      requestedPath = listing?.path ?? lastDirectoryPath;
    }
    try {
      const result = 'path' in request
        ? await browseConfiguredLocalDirectories(rootAtRequest, requested ?? '/', csrfAtRequest, fetch, { signal: controller.signal })
        : await continueConfiguredLocalDirectories(rootAtRequest, request.cursor, csrfAtRequest, fetch, { signal: controller.signal });
      if (
        version !== requestGeneration ||
        controller.signal.aborted ||
        rootID !== rootAtRequest ||
        csrfToken !== csrfAtRequest ||
        disabled
      ) return;
      if (navigation === 'start') navigationHistory = [];
      else if (navigation === 'push' && previousPath && previousPath !== result.path) {
        navigationHistory = [...navigationHistory, previousPath];
      }
      listing = result;
      lastDirectoryPath = result.path;
      statusMessage = `${result.directories.length} folder${result.directories.length === 1 ? '' : 's'} shown.`;
    } catch (error) {
      if (version !== requestGeneration || controller.signal.aborted || isAbortError(error)) return;
      if (isStaleCursor(error)) {
        // Retain the current folder label but drop all expired capabilities so
        // the only recovery is an explicit fresh path request.
        if (listing) listing = { ...listing, next_cursor: undefined, previous_cursor: undefined };
      }
      errorMessage = browseError(error);
    } finally {
      if (version === requestGeneration) {
        loading = false;
        if (activeController === controller) activeController = null;
      }
    }
  }

  function openModal() {
    if (disabled || !rootID || !dialog || dialog.open) return;
    invalidateScope();
    dialog.showModal();
    void tick().then(() => closeButton?.focus({ preventScroll: true }));
    void loadPage({ path: path || '/' }, 'start');
  }

  function closeModal(returnFocus = true) {
    invalidateScope(false);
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
    void loadPage({ path: previous }, 'replace');
  }

  function goUp() {
    if (loading || !parentPath) return;
    void loadPage({ path: parentPath }, 'push');
  }

  function goToBreadcrumb(breadcrumbPath: string) {
    if (loading || breadcrumbPath === listing?.path) return;
    void loadPage({ path: breadcrumbPath }, 'start');
  }

  function loadCursor(cursor: string | undefined) {
    if (loading || !cursor) return;
    void loadPage({ cursor }, 'replace');
  }

  function retry() {
    if (loading) return;
    if (isStaleCursorMessage() && lastDirectoryPath) {
      void loadPage({ path: lastDirectoryPath }, 'start');
      return;
    }
    if (requestedPath) void loadPage({ path: requestedPath }, 'replace');
  }

  function isStaleCursorMessage() {
    return errorMessage === 'This folder listing expired. Refresh the folder to continue.';
  }

  function selectCurrentFolder() {
    if (!listing) return;
    path = listing.path;
    pathInput = listing.path;
    statusMessage = 'Folder selected. It will be checked again when you authorize the source.';
    closeModal();
  }

  function handlePathInput(event: Event) {
    const input = event.currentTarget as HTMLInputElement;
    const normalized = normalizeLocalPath(input.value);
    if (normalized === null) {
      input.setCustomValidity('Use a canonical folder within this configured root.');
      return;
    }
    input.setCustomValidity('');
    path = normalized;
  }

  function useTypedPath() {
    const normalized = normalizeLocalPath(pathInput);
    if (normalized === null) {
      errorMessage = 'Use a canonical folder within this configured root, such as /2026/Summer.';
      return;
    }
    path = normalized;
    pathInput = normalized;
    errorMessage = '';
    statusMessage = 'Typed folder selected. It will be checked again when you authorize the source.';
  }
</script>

<section class="configured-local-picker" aria-label="Choose a configured local folder">
  <label for="configured-local-source-path">
    <span>Folder within configured root</span>
    <input
      bind:this={pathInputElement}
      id="configured-local-source-path"
      name="root_path"
      bind:value={pathInput}
      required
      maxlength="4096"
      placeholder="/"
      autocomplete="off"
      disabled={disabled}
      aria-describedby="configured-local-source-path-help"
      oninput={handlePathInput}
    />
  </label>
  <p id="configured-local-source-path-help" class="picker-help">
    Use / for the selected root, type a canonical descendant, or browse below the configured root.
  </p>

  <div class="picker-actions">
    <button
      bind:this={browseButton}
      class="secondary-action"
      type="button"
      onclick={openModal}
      disabled={disabled || !rootID}
    >
      Browse folders
    </button>
    <button class="quiet-action" type="button" onclick={useTypedPath} disabled={disabled}>
      Use typed folder
    </button>
  </div>

  {#if errorMessage && !dialog?.open}
    <p class="picker-message error" role="alert">{errorMessage}</p>
  {/if}
  {#if statusMessage}
    <p class="picker-message success" role="status">{statusMessage}</p>
  {/if}
</section>

<dialog
  bind:this={dialog}
  class="configured-local-picker-dialog"
  aria-modal="true"
  aria-labelledby="configured-local-picker-title"
  aria-describedby="configured-local-picker-description"
  onclick={handleDialogClick}
  oncancel={handleCancel}
  onkeydown={handleKeydown}
>
  <section class="configured-local-picker-panel" role="group" aria-label="Choose a configured local folder" aria-busy={loading}>
    <header class="picker-dialog-heading">
      <div>
        <span class="eyebrow">Configured local root</span>
        <h2 id="configured-local-picker-title">Choose a folder</h2>
        <p id="configured-local-picker-description">
          Browse the exposed root-relative folders, then select the folder currently open. This does not authorize the source until you submit the form.
        </p>
      </div>
      <button bind:this={closeButton} class="quiet-action" type="button" onclick={() => closeModal()}>Close</button>
    </header>

    <p class="picker-provider" aria-label="Current configured root">{rootLabel}</p>

    {#if errorMessage}
      <div class="picker-message error" role="alert">
        <p>{errorMessage}</p>
        <button class="secondary-action" type="button" onclick={retry} disabled={loading || !requestedPath}>
          {loading ? 'Loading…' : isStaleCursorMessage() ? 'Refresh folder' : 'Try again'}
        </button>
      </div>
    {:else if loading && !listing}
      <p class="picker-message" role="status">Loading folders…</p>
    {/if}

    {#if listing}
      <nav class="picker-breadcrumbs" aria-label="Folder breadcrumbs">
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

      <div class="picker-browser-heading">
        <div>
          <strong>Current folder</strong>
          <small>{listing.directories.length} folder{listing.directories.length === 1 ? '' : 's'} on this page</small>
        </div>
        <div class="picker-actions">
          <button class="quiet-action" type="button" onclick={goBack} disabled={loading || navigationHistory.length === 0}>Back</button>
          <button class="quiet-action" type="button" onclick={goUp} disabled={loading || !parentPath}>Up</button>
          <button class="primary-action" type="button" onclick={selectCurrentFolder} disabled={loading}>Select current folder</button>
        </div>
      </div>

      {#if listing.directories.length === 0}
        <p class="picker-empty">No immediate subfolders are available here.</p>
      {:else}
        <ul class="picker-directory-list" aria-label="Folders on this page">
          {#each listing.directories as directory (directory.path)}
            <li>
              <button class="directory-open" type="button" onclick={() => void loadPage({ path: directory.path }, 'push')} disabled={loading}>
                {directory.name}
              </button>
              <span class="directory-action-hint">Open folder</span>
            </li>
          {/each}
        </ul>
      {/if}

      {#if listing.previous_cursor || listing.next_cursor}
        <nav class="picker-pagination" aria-label="Folder pages">
          <button class="quiet-action" type="button" onclick={() => loadCursor(listing?.previous_cursor)} disabled={loading || !listing.previous_cursor}>Previous</button>
          <span aria-live="polite">Showing one bounded page</span>
          <button class="quiet-action" type="button" onclick={() => loadCursor(listing?.next_cursor)} disabled={loading || !listing.next_cursor}>Next</button>
        </nav>
      {/if}
    {/if}
  </section>
</dialog>

<style>
  .configured-local-picker { display: grid; gap: 8px; min-width: 0; }
  .configured-local-picker > label { display: grid; gap: 6px; color: var(--ink-soft); font-size: 9px; font-weight: 700; }
  .picker-help, .picker-message, .picker-empty { margin: 0; font-size: 9px; line-height: 1.45; }
  .picker-help, .picker-empty { color: var(--ink-faint); }
  .picker-actions, .picker-browser-heading, .picker-pagination, .picker-directory-list li { display: flex; align-items: center; gap: 8px; }
  .picker-actions { flex-wrap: wrap; }
  .picker-actions button { min-height: 31px; padding-inline: 9px; border: 1px solid var(--line); border-radius: 7px; }
  .picker-message.success { color: var(--green); }
  .picker-message.error { color: var(--danger); }
  .picker-message.error p { margin: 0 0 8px; }
  .configured-local-picker-dialog { width: min(680px, calc(100vw - 32px)); max-width: 680px; max-height: calc(100vh - 32px); padding: 0; border: 1px solid var(--line); border-radius: 14px; color: var(--ink); background: var(--paper); box-shadow: 0 24px 80px rgb(0 0 0 / 42%); }
  .configured-local-picker-dialog::backdrop { background: rgb(10 8 12 / 68%); }
  .configured-local-picker-panel { display: grid; gap: 14px; max-height: calc(100vh - 32px); overflow: hidden; padding: 22px; }
  .picker-dialog-heading { display: flex; align-items: flex-start; justify-content: space-between; gap: 16px; }
  .picker-dialog-heading > div:first-child { display: grid; gap: 5px; min-width: 0; }
  .picker-dialog-heading h2 { margin: 0; font-size: 23px; }
  .picker-dialog-heading p { max-width: 560px; margin: 0; color: var(--ink-soft); font-size: 10px; line-height: 1.5; }
  .picker-provider { margin: 0; color: var(--ink-soft); font-size: 10px; font-weight: 700; }
  .picker-breadcrumbs { display: flex; flex-wrap: wrap; align-items: center; gap: 5px; min-height: 31px; padding: 6px 8px; border: 1px solid var(--line); border-radius: 7px; color: var(--ink-soft); font-size: 10px; }
  .picker-breadcrumbs button { padding: 2px; border: 0; color: var(--purple-deep); background: transparent; cursor: pointer; font: inherit; font-weight: 700; }
  .picker-breadcrumbs button:hover { text-decoration: underline; }
  .picker-browser-heading { justify-content: space-between; align-items: flex-start; }
  .picker-browser-heading > div:first-child { display: grid; gap: 3px; min-width: 0; }
  .picker-browser-heading strong { font-size: 12px; }
  .picker-browser-heading small { color: var(--ink-faint); font-size: 9px; }
  .picker-directory-list { display: grid; gap: 4px; max-height: min(46vh, 420px); margin: 0; padding: 0 4px 0 0; overflow: auto; list-style: none; }
  .picker-directory-list li { justify-content: space-between; min-width: 0; padding: 7px 8px; border-bottom: 1px solid var(--line); }
  .picker-directory-list li:last-child { border-bottom: 0; }
  .directory-open { min-width: 0; overflow: hidden; border: 0; color: var(--purple-deep); background: transparent; cursor: pointer; font: inherit; font-size: 11px; font-weight: 700; text-align: left; text-overflow: ellipsis; white-space: nowrap; }
  .directory-open:hover { text-decoration: underline; }
  .directory-action-hint { flex: 0 0 auto; color: var(--ink-faint); font-size: 9px; }
  .picker-pagination { justify-content: space-between; }
  .picker-pagination span { color: var(--ink-faint); font-size: 9px; }
  .configured-local-picker-dialog button:focus-visible { outline: 2px solid var(--purple); outline-offset: 2px; }
  @media (max-width: 620px) {
    .configured-local-picker-panel { padding: 16px; }
    .picker-dialog-heading, .picker-browser-heading { display: grid; }
    .picker-browser-heading .picker-actions { justify-content: flex-start; }
  }
</style>
