<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession } from './auth';
  import { settingsProblem, settingsRequest } from './settings-api';

  /** `waiting` counts the photos that lack a picture, `failed` those whose file cannot be read. */
  type Status = { large_in_advance: boolean; waiting: number; failed: number };

  let { auth }: { auth: AuthenticatedSession } = $props();

  let status = $state<Status | null>(null);
  let inAdvance = $state(false);
  let busy = $state(false);
  let problem = $state('');

  const refreshAfter = 5_000;
  // An answer that was already under way when something changed is out of date.
  let changes = 0;

  onMount(() => {
    let timer: ReturnType<typeof setTimeout> | undefined;
    let left = false;
    async function refresh() {
      try {
        if (document.visibilityState !== 'hidden') {
          const before = changes;
          const current = await settingsRequest<Status>('previews');
          if (before === changes && !left) show(current);
        }
      } catch {
        if (!status) problem = 'The previews setting could not be loaded. Reload the page to try again.';
      }
      if (!left) timer = setTimeout(refresh, refreshAfter);
    }
    void refresh();
    return () => {
      left = true;
      clearTimeout(timer);
    };
  });

  function show(current: Status) {
    status = current;
    inAdvance = current.large_in_advance;
  }

  async function change(path: string, method: 'PUT' | 'POST', failure: string, body?: unknown) {
    busy = true;
    changes += 1;
    problem = '';
    try {
      show(await settingsRequest<Status>(path, { method, csrfToken: auth.csrf_token, body }));
    } catch (error) {
      if (status) inAdvance = status.large_in_advance;
      problem = settingsProblem(error, {}, failure);
    } finally {
      changes += 1;
      busy = false;
    }
  }

  function photos(count: number, one: string, many: string) {
    return count === 1 ? `One photo ${one}` : `${count.toLocaleString('en-GB')} photos ${many}`;
  }
</script>

<section class="settings-view" aria-labelledby="preview-settings-title">
  <header class="settings-heading"><h1 id="preview-settings-title">Previews</h1></header>

  <div class="settings-card settings-form">
    <fieldset disabled={!status || busy}>
      <legend>How should the gallery prepare your photos?</legend>

      <p>
        The gallery shows smaller copies, so that pages open quickly. It makes them by itself and leaves your original
        files as they are.
      </p>

      <label class="choice">
        <input
          type="checkbox" bind:checked={inAdvance}
          onchange={() => change('previews', 'PUT', 'The choice could not be saved. Try again.', { large_in_advance: inAdvance })}
        />
        <span>
          <strong>Make the large previews in advance</strong>
          <small>
            Every photo then opens at once, for the price of more disk space. Without this, the large preview is made when
            somebody opens the photo for the first time.
          </small>
        </span>
      </label>

      {#if status}
        <div class="progress" role="status">
          <p>{status.waiting ? `${photos(status.waiting, 'is', 'are')} waiting for previews.` : 'All previews are ready.'}</p>
          {#if status.failed}
            <p>
              {photos(status.failed, 'could', 'could')} not be read.
              <button
                type="button"
                onclick={() => change('previews/retry', 'POST', 'The photos could not be tried again. Wait a moment and repeat it.')}
              >Try again</button>
            </p>
          {/if}
        </div>
      {/if}

      <div class="actions">
        <button
          class="secondary-action" type="button" aria-describedby="make-again-help"
          onclick={() => change('previews/remake', 'POST', 'The previews could not be ordered. Try again.')}
        >Make all previews again</button>
      </div>
      <small id="make-again-help">
        Only useful when previews look wrong, or when an update improves them. The present ones stay until the new ones are ready.
      </small>
    </fieldset>
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  </div>
</section>

<style>
  p {
    margin: 0;
    font-size: 14px;
    line-height: 1.5;
  }

  .progress {
    display: grid;
    gap: 4px;
    padding: 14px 16px;
    border-radius: 8px;
    background: var(--paper-deep);
  }

  .progress button {
    padding: 4px;
    border: 0;
    color: var(--purple-deep);
    background: none;
    font: inherit;
    font-weight: 600;
    text-decoration: underline;
    cursor: pointer;
  }

  #make-again-help {
    margin-top: -8px;
  }
</style>
