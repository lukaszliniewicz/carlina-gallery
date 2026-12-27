<script lang="ts">
  import { onMount, tick } from 'svelte';

  import {
    getUploadDestinations,
    type UploadDestinationsResult,
    type UploadQueueItem
  } from './uploads';

  let {
    open = false,
    queue = null,
    items = [],
    onrequestclose
  }: {
    open?: boolean;
    queue?: import('./uploads').BrowserUploadQueue | null;
    items?: UploadQueueItem[];
    onrequestclose: () => void;
  } = $props();

  let dialog = $state<HTMLDialogElement>();
  let closeButton = $state<HTMLButtonElement>();
  let fileInput = $state<HTMLInputElement>();
  let destinations = $state<UploadDestinationsResult | null>(null);
  let selectedDestinationID = $state('');
  let relativeChild = $state('/');
  let relativeChildError = $state('');
  let loadingDestinations = $state(false);
  let destinationsLoaded = $state(false);
  let destinationsLoadAttempted = $state(false);
  let errorMessage = $state('');

  const managedDestinations = $derived(
    destinations?.destinations.filter((destination) => destination.kind === 'managed_originals') ?? []
  );
  const nextcloudDestinations = $derived(
    destinations?.destinations.filter((destination) => destination.kind === 'nextcloud_dav') ?? []
  );
  const selectedDestination = $derived(
    destinations?.destinations.find((destination) => destination.id === selectedDestinationID)
  );
  const hasActiveTransfer = $derived(items.some((item) => item.state === 'queued' || item.state === 'uploading'));

  onMount(() => {
    if (open && !destinationsLoadAttempted) void loadDestinations();
  });

  $effect(() => {
    if (!dialog) return;
    if (queue && destinations) queue.configure(destinations.limits);
    if (open && !dialog.open) {
      dialog.showModal();
      void tick().then(() => closeButton?.focus());
      if (!destinationsLoaded && !loadingDestinations && !destinationsLoadAttempted) void loadDestinations();
    } else if (!open && dialog.open) {
      dialog.close();
    }
  });

  async function loadDestinations() {
    if (loadingDestinations) return;
    destinationsLoadAttempted = true;
    loadingDestinations = true;
    errorMessage = '';
    try {
      const result = await getUploadDestinations();
      destinations = result;
      destinationsLoaded = true;
      selectedDestinationID = result.destinations.find((destination) => destination.kind === 'managed_originals')?.id ?? '';
      queue?.configure(result.limits);
    } catch {
      errorMessage = 'Upload destinations could not be loaded. Try again.';
    } finally {
      loadingDestinations = false;
    }
  }

  function retryLoadDestinations() {
    destinationsLoadAttempted = false;
    void loadDestinations();
  }

  function enqueueFiles(files: Iterable<File>) {
    if (!queue || !selectedDestinationID) return;
    const child = selectedDestination?.can_select_child ? normalizeRelativeChild(relativeChild) : '';
    if (child === null) {
      relativeChildError = 'Use a folder below the connected root, such as /2026/Summer.';
      return;
    }
    relativeChildError = '';
    queue.enqueue(files, selectedDestinationID, child);
  }

  function chooseFiles(event: Event) {
    const target = event.currentTarget as HTMLInputElement;
    const files = [...(target.files ?? [])];
    if (files.length) enqueueFiles(files);
    // The queue retains the File objects only in this live component, so a
    // later selection can include the same file without browser persistence.
    target.value = '';
  }

  function handleDragOver(event: DragEvent) {
    if (event.dataTransfer?.types.includes('Files')) event.preventDefault();
  }

  function handleDrop(event: DragEvent) {
    if (!event.dataTransfer?.files.length) return;
    event.preventDefault();
    enqueueFiles([...event.dataTransfer.files]);
  }

  function handlePaste(event: ClipboardEvent) {
    const target = event.target;
    if (target instanceof HTMLInputElement || target instanceof HTMLTextAreaElement || target instanceof HTMLSelectElement || (target instanceof HTMLElement && target.isContentEditable)) return;
    const clipboardItems = event.clipboardData?.items;
    const files = clipboardItems?.length
      ? [...clipboardItems].filter((item) => item.kind === 'file').map((item) => item.getAsFile()).filter((file): file is File => file !== null)
      : [...(event.clipboardData?.files ?? [])];
    if (!files.length) return;
    event.preventDefault();
    enqueueFiles([...files]);
  }

  function openFileChooser() {
    if (!selectedDestinationID || !queue) return;
    if (selectedDestination?.can_select_child && normalizeRelativeChild(relativeChild) === null) {
      relativeChildError = 'Use a folder below the connected root, such as /2026/Summer.';
      return;
    }
    relativeChildError = '';
    fileInput?.click();
  }

  function changeDestination() {
    relativeChild = '/';
    relativeChildError = '';
  }

  function normalizeRelativeChild(value: string) {
    const normalized = value.trim();
    if (normalized === '' || normalized === '/') return '/';
    if (!normalized.startsWith('/') || normalized.startsWith('//') || normalized.endsWith('/') || /[\\\u0000-\u001f\u007f]/.test(normalized)) {
      return null;
    }
    const segments = normalized.slice(1).split('/');
    if (segments.some((segment) => segment === '' || segment === '.' || segment === '..')) return null;
    return normalized;
  }

  function itemLabel(item: UploadQueueItem) {
    switch (item.state) {
      case 'queued':
        return 'Queued';
      case 'uploading':
        return `${Math.round(item.progress * 100)}% uploaded`;
      case 'processing':
        return 'Inspecting';
      case 'ready':
        return 'Ready';
      case 'conflict':
        return 'Needs attention';
      case 'cancelled':
        return 'Cancelled';
      default:
        return 'Failed';
    }
  }

  function formatBytes(bytes: number) {
    if (bytes < 1024 * 1024) return `${Math.max(1, Math.floor(bytes / 1024))} KB`;
    return `${(bytes / (1024 * 1024)).toFixed(bytes >= 100 * 1024 * 1024 ? 0 : 1)} MB`;
  }

  function requestClose() {
    // Closing the view leaves accepted work in memory so it can continue to be
    // checked if reopened. Only an in-flight raw transfer has a real abort.
    onrequestclose();
  }

  function handleCancel(event: Event) {
    event.preventDefault();
    requestClose();
  }
</script>

<dialog
  bind:this={dialog}
  class="upload-workspace"
  aria-modal="true"
  aria-labelledby="upload-workspace-title"
  aria-describedby="upload-workspace-description"
  onclick={(event) => {
    if (event.target === event.currentTarget) requestClose();
  }}
  oncancel={handleCancel}
  onpaste={handlePaste}
>
  <section class="upload-workspace-panel" role="group" aria-label="Upload photographs" aria-busy={loadingDestinations} ondragover={handleDragOver} ondrop={handleDrop}>
    <header>
      <div>
        <span class="eyebrow">Add originals</span>
        <h2 id="upload-workspace-title">Upload photographs</h2>
        <p id="upload-workspace-description">
          Each photograph is sent independently, so one problem never discards the rest of your selection.
        </p>
      </div>
      <button bind:this={closeButton} class="quiet-action" type="button" onclick={requestClose}>Close</button>
    </header>

    {#if errorMessage}
      <div class="upload-error" role="alert">
        <p>{errorMessage}</p>
        <button class="secondary-action" type="button" onclick={retryLoadDestinations} disabled={loadingDestinations}>
          {loadingDestinations ? 'Loading…' : 'Try again'}
        </button>
      </div>
    {:else if loadingDestinations && !destinations}
      <p class="upload-loading" aria-live="polite">Loading destinations…</p>
    {:else if destinations}
      <div class="upload-controls">
        <label for="upload-destination">
          <span>Destination</span>
          <select id="upload-destination" bind:value={selectedDestinationID} onchange={changeDestination} disabled={destinations.destinations.length === 0}>
            {#if managedDestinations.length}
              <optgroup label="Managed originals">
                {#each managedDestinations as destination (destination.id)}
                  <option value={destination.id}>{destination.label}</option>
                {/each}
              </optgroup>
            {/if}
            {#if nextcloudDestinations.length}
              <optgroup label="Nextcloud">
                {#each nextcloudDestinations as destination (destination.id)}
                  <option value={destination.id}>{destination.label}</option>
                {/each}
              </optgroup>
            {/if}
          </select>
        </label>
        {#if destinations.destinations.length === 0}
          <p class="upload-destination-note" role="status">No upload destination is available for this account.</p>
        {:else}
          <p class="upload-destination-note">
            Up to {formatBytes(destinations.limits.max_bytes)} per photograph; at most {Math.min(destinations.limits.max_concurrency, 16)} transfer{Math.min(destinations.limits.max_concurrency, 16) === 1 ? '' : 's'} at once.
          </p>
        {/if}
        {#if selectedDestination?.can_select_child}
          <label for="upload-relative-child">
            <span>Folder inside the connected root</span>
            <input
              id="upload-relative-child"
              type="text"
              bind:value={relativeChild}
              aria-describedby="upload-relative-child-note"
              aria-invalid={relativeChildError ? 'true' : undefined}
              placeholder="/2026/Summer"
              oninput={() => (relativeChildError = '')}
            />
          </label>
          <p id="upload-relative-child-note" class:upload-field-error={relativeChildError} class="upload-destination-note">
            {relativeChildError || 'Use / for the connected root, or enter an existing subfolder. Uploading does not create folders.'}
          </p>
        {/if}
        <input
          bind:this={fileInput}
          class="upload-file-input"
          type="file"
          multiple
          aria-label="Choose photographs to upload"
          onchange={chooseFiles}
        />
        <button class="primary-action" type="button" onclick={openFileChooser} disabled={!selectedDestinationID || !queue}>
          Choose photographs
        </button>
      </div>

      {#if items.length}
        <section class="upload-queue" aria-labelledby="upload-queue-title" aria-live="polite">
          <div class="upload-queue-heading">
            <h3 id="upload-queue-title">Upload queue</h3>
            {#if hasActiveTransfer}<span>Transfers continue while this view is open.</span>{/if}
          </div>
          <ul>
            {#each items as item (item.id)}
              <li class:failed={item.state === 'failed' || item.state === 'conflict'} class:ready={item.state === 'ready'}>
                <div class="upload-item-copy">
                  <strong>{item.file.name}</strong>
                  <span>{formatBytes(item.file.size)} · {itemLabel(item)}</span>
                  <small>{item.message}</small>
                </div>
                <div class="upload-item-status">
                  <progress
                    aria-label={`Upload progress for ${item.file.name}`}
                    max="1"
                    value={item.progress}
                  ></progress>
                  {#if item.state === 'queued' || item.state === 'uploading'}
                    <button class="quiet-action" type="button" onclick={() => queue?.cancelTransfer(item.id)}>Cancel transfer</button>
                  {:else if item.state === 'failed' && item.retryable}
                    <button class="secondary-action" type="button" onclick={() => queue?.retry(item.id)}>Retry</button>
                  {:else if item.state === 'ready' || item.state === 'failed' || item.state === 'conflict' || item.state === 'cancelled'}
                    <button class="quiet-action" type="button" onclick={() => queue?.remove(item.id)}>Remove</button>
                  {/if}
                </div>
              </li>
            {/each}
          </ul>
        </section>
      {/if}
    {/if}
  </section>
</dialog>

<style>
  .upload-workspace {
    width: min(680px, calc(100vw - 30px));
    max-width: 680px;
    padding: 0;
    border: 1px solid var(--line-strong);
    border-radius: var(--radius-lg);
    color: var(--ink);
    background: var(--paper-raised);
    box-shadow: 0 26px 90px rgba(24, 18, 26, 0.35);
  }

  .upload-workspace::backdrop { background: rgba(26, 19, 29, 0.62); }

  .upload-workspace-panel { display: grid; gap: 20px; padding: clamp(20px, 4vw, 32px); }

  header,
  .upload-queue-heading,
  .upload-item-status {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 14px;
  }

  h2,
  h3 { margin: 5px 0 0; font-family: Georgia, "Times New Roman", serif; font-weight: 500; }
  h2 { font-size: clamp(27px, 5vw, 37px); letter-spacing: -0.04em; }
  h3 { font-size: 18px; }

  header p,
  .upload-destination-note,
  .upload-loading,
  .upload-item-copy span,
  .upload-item-copy small,
  .upload-queue-heading span { color: var(--ink-soft); font-size: 11px; line-height: 1.5; }
  header p { max-width: 510px; margin: 9px 0 0; }

  .upload-controls { display: grid; gap: 10px; }
  .upload-controls label { display: grid; gap: 6px; color: var(--ink-soft); font-size: 10px; font-weight: 750; }
  select {
    min-height: 42px;
    padding: 0 11px;
    border: 1px solid var(--line-strong);
    border-radius: 9px;
    color: var(--ink);
    background: var(--paper);
  }
  input[type='text'] {
    min-height: 42px;
    padding: 0 11px;
    border: 1px solid var(--line-strong);
    border-radius: 9px;
    color: var(--ink);
    background: var(--paper);
  }
  input[aria-invalid='true'] { border-color: rgba(143, 67, 60, 0.7); }
  .upload-destination-note,
  .upload-loading { margin: 0; }
  .upload-field-error { color: #b86961; }
  .upload-file-input { position: absolute; width: 1px; height: 1px; overflow: hidden; clip: rect(0 0 0 0); clip-path: inset(50%); white-space: nowrap; }

  .upload-error { display: flex; align-items: center; justify-content: space-between; gap: 14px; padding: 13px; border: 1px solid rgba(143, 67, 60, 0.35); border-radius: 10px; color: var(--danger); background: rgba(143, 67, 60, 0.08); }
  .upload-error p { margin: 0; font-size: 12px; }

  .upload-queue { display: grid; gap: 10px; padding-top: 4px; border-top: 1px solid var(--line); }
  .upload-queue-heading { align-items: baseline; }
  .upload-queue-heading h3 { margin: 0; }
  ul { display: grid; gap: 8px; margin: 0; padding: 0; list-style: none; }
  li { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 14px; align-items: center; padding: 12px; border: 1px solid var(--line); border-radius: 11px; background: color-mix(in srgb, var(--paper) 60%, transparent); }
  li.ready { border-color: color-mix(in srgb, var(--green) 45%, var(--line)); }
  li.failed { border-color: rgba(143, 67, 60, 0.4); }
  .upload-item-copy { display: grid; min-width: 0; gap: 2px; }
  .upload-item-copy strong { overflow: hidden; font-size: 12px; text-overflow: ellipsis; white-space: nowrap; }
  .upload-item-copy small { color: var(--ink-faint); }
  .upload-item-status { align-items: center; min-width: 148px; }
  progress { width: 88px; height: 8px; accent-color: var(--purple-deep); }

  @media (max-width: 540px) {
    .upload-workspace { width: min(100vw - 20px, 680px); }
    header,
    li { grid-template-columns: 1fr; }
    header { align-items: stretch; }
    header > .quiet-action { justify-self: end; }
    .upload-item-status { justify-content: space-between; min-width: 0; }
    progress { flex: 1; }
  }
</style>
