<!-- What a gallery can do besides showing photos. Everything here is off until somebody wants it. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import { roughly } from '../arrivals/duration';
  import type { AuthenticatedSession } from '../auth';
  import { keepTrying } from '../keep-trying';
  import { getMap, OPEN_FREE_MAP_STYLE, saveMap } from '../maps';
  import { session } from '../session.svelte';
  import { settingsRequest } from '../settings-api';
  import { leaveBehind } from '../steps/steps.svelte';
  import { t } from '../text';
  import Explain from '../ui/Explain.svelte';
  import { uploads } from '../uploads/uploads.svelte';

  let { auth }: { auth: AuthenticatedSession } = $props();

  type Pace = 'full' | 'background';
  type Limits = { pace: Pace; computer: { at_once: Record<Pace, number> } };
  const parts = ['search', 'faces', 'map', 'pace'] as const;
  type Part = (typeof parts)[number];
  type Model = { state: 'absent' | 'fetching' | 'ready'; bytes: number; problem: string; photos: number; seconds: number };

  const words = $derived(t.setup.more);
  const id = $props.id();

  let model = $state.raw<Model>();
  let limits = $state.raw<Limits>();
  /** What applies at present. A part is missing until the gallery has said so, and nobody can change it before. */
  const now = $state<{ search?: boolean; faces?: boolean; map?: boolean; pace?: Pace }>({});
  /** The parts that could not be loaded so far. The page asks again only for those with a problem. */
  const late = $state<Partial<Record<Part, 'gone' | 'problem'>>>({});
  const wanted = $state<{ search: boolean; faces: boolean; map: boolean; pace: Pace }>({ search: false, faces: false, map: false, pace: 'full' });
  const asked = $derived(parts.every((part) => now[part] !== undefined || late[part]));
  let left = false;
  let saving = $state(false);
  let failed = $state.raw<string[]>([]);

  const possible = $derived(!!model && model.problem !== 'not_possible');

  onMount(() => {
    const ask = <T>(part: Part, load: () => Promise<T>, show: (found: T) => void) => keepTrying(load, (found) => {
      show(found);
      late[part] = undefined;
    }, (why) => (late[part] = why));
    const stops = [
      ask('search', () => settingsRequest<Model>('ai/search/own'), (found) => { model = found; now.search = wanted.search = found.state !== 'absent'; }),
      ask('faces', () => settingsRequest<{ enabled: boolean }>('faces'), ({ enabled }) => { now.faces = wanted.faces = enabled; }),
      ask('map', getMap, ({ style_url }) => { now.map = wanted.map = style_url !== ''; }),
      ask('pace', () => settingsRequest<Limits>('importing'), (found) => { limits = found; now.pace = wanted.pace = found.pace; })
    ];
    return () => {
      left = true;
      for (const stop of stops) stop();
    };
  });

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (saving) return;
    saving = true;
    failed = [];
    const put = (path: string, body: unknown) => settingsRequest(path, { method: 'PUT', csrfToken: auth.csrf_token, body });
    const libraries = auth.memberships.filter(({ role }) => role === 'owner' || role === 'manager').map(({ library_id }) => library_id);
    const changes = {
      search: () => settingsRequest('ai/search/own', wanted.search
        ? { method: 'POST', csrfToken: auth.csrf_token, body: { library_ids: libraries } }
        : { method: 'DELETE', csrfToken: auth.csrf_token }),
      faces: () => put('faces', wanted.faces ? { enabled: true, model: 'sface' } : { enabled: false }),
      map: () => saveMap(wanted.map ? OPEN_FREE_MAP_STYLE : ''),
      pace: () => {
        const { computer: _, ...rest } = limits!;
        return put('importing', { ...rest, pace: wanted.pace });
      }
    };
    const map = wanted.map && !now.map;
    for (const key of parts) {
      if (now[key] === undefined || now[key] === wanted[key]) continue;
      try {
        await changes[key]();
        Object.assign(now, { [key]: wanted[key] });
      } catch {
        failed = [...failed, words.names[key]];
      }
    }
    await session.refreshConfig();
    saving = false;
    if (failed.length) return;
    leaveBehind('previews', 'search', 'faces');
    if (left) return;
    // Only a page that is loaded anew may use another map server. Uploads would not survive that.
    if (map && !uploads.busy) location.assign('/');
    else await goto('/');
  }
</script>

{#snippet again(part: Part)}{#if late[part]}{late[part] === 'gone' ? t.common.loadProblem : t.common.tryingAgain}{/if}{/snippet}

<form class="settings-form" onsubmit={save}>
  <fieldset disabled={!asked || saving}>
    <div class="with-more">
      <label class="choice">
        <input type="checkbox" bind:checked={wanted.search} disabled={!possible} />
        <span>
          <strong>{words.names.search}</strong>
          <small>
            {words.search}
            {#if model && !possible}{t.ai.own.problems.not_possible}
            {:else if model?.photos}{t.ai.own.time(model.photos, roughly(model.seconds / 60))}{/if} {@render again('search')}
          </small>
        </span>
      </label>
      <Explain about={words.names.search}>
        <p>{t.ai.own.help}</p>
        {#if model}<p>{t.ai.own.size(Math.round(model.bytes / 1000 ** 2))}</p>{/if}
      </Explain>
    </div>
    <div class="with-more">
      <label class="choice">
        <input type="checkbox" bind:checked={wanted.faces} disabled={now.faces === undefined} />
        <span><strong>{words.names.faces}</strong><small>{words.faces} {@render again('faces')}</small></span>
      </label>
      <Explain about={words.names.faces}><p>{t.faceSettings.help}</p><p>{words.stronger}</p></Explain>
    </div>
    <label class="choice">
      <input type="checkbox" bind:checked={wanted.map} disabled={now.map === undefined} />
      <span><strong>{words.names.map}</strong><small>{words.map} {@render again('map')}</small></span>
    </label>
    {#if limits}
      <div class="pace" role="radiogroup" aria-labelledby="{id}-pace">
        <h2 id="{id}-pace">{words.names.pace}</h2>
        {#each ['full', 'background'] as const as pace (pace)}
          {@const { name, help } = t.importSettings.paces[pace]}
          <label class="choice">
            <input type="radio" name="pace" value={pace} bind:group={wanted.pace} />
            <span><strong>{name}</strong><small>{help(limits.computer.at_once[pace])}</small></span>
          </label>
        {/each}
      </div>
    {/if}
    <div class="actions"><button class="primary-action" type="submit">{saving ? t.common.saving : words.done}</button></div>
  </fieldset>
  {#if failed.length}<p class="form-message error" role="alert">{words.problem(failed.join(', '))} <a href="/">{words.anyway}</a></p>{/if}
</form>

<style>
  .with-more {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto;
    gap: 16px;
  }

  .pace {
    display: grid;
    padding-top: 24px;
    gap: 14px;
    border-top: 1px solid var(--line);
  }

  h2 {
    font-size: 18px;
  }
</style>
