<!-- Where the photos are: each place is connected right here. What has been added is above, with how far it is. -->
<script lang="ts">
  import { onMount, tick } from 'svelte';
  import type { AuthenticatedSession } from '../auth';
  import { session } from '../session.svelte';
  import { describeSource } from '../source-status';
  import { listSources, type SourceBinding } from '../sources';
  import { t } from '../text';
  import Icon, { type IconName } from '../ui/Icon.svelte';
  import { uploads } from '../uploads/uploads.svelte';
  import FromNextcloud from './FromNextcloud.svelte';
  import FromServer from './FromServer.svelte';

  let { auth, next }: { auth: AuthenticatedSession; /** The address of what comes after this. */ next: string } = $props();

  type Way = 'nextcloud' | 'server' | 'device';
  const icons: Record<Way, IconName> = { nextcloud: 'cloud', server: 'folder', device: 'upload' };

  const words = $derived(t.setup.photos);
  const id = $props.id();
  const administrator = $derived(auth.user.system_role === 'admin');
  const ways = $derived<Way[]>([
    ...(session.config?.source_management_enabled && (administrator || session.config.nextcloud_linking_enabled) ? ['nextcloud' as const] : []),
    ...(session.config?.source_management_enabled && administrator ? ['server' as const] : []),
    ...(session.config?.browser_upload_enabled ? ['device' as const] : [])
  ]);

  let open = $state<Way>();
  let sources = $state.raw<SourceBinding[]>([]);
  const some = $derived(sources.length > 0 || uploads.all.length > 0);
  let timer: ReturnType<typeof setTimeout> | undefined;
  // Only the answer to the newest question counts.
  let latest = 0;

  onMount(() => {
    void follow();
    return () => {
      latest += 1;
      clearTimeout(timer);
    };
  });

  async function follow() {
    clearTimeout(timer);
    const turn = ++latest;
    const found = document.visibilityState === 'hidden' ? undefined : await listSources().then((answer) => answer.sources, () => undefined);
    if (turn !== latest) return;
    if (found) sources = found;
    timer = setTimeout(follow, 2500);
  }

  let coming = $state<HTMLElement>();
  async function added(source: SourceBinding) {
    sources = [source, ...sources.filter(({ id }) => id !== source.id)];
    open = undefined;
    void follow();
    await tick();
    coming?.focus();
  }

  const progress = ({ status }: SourceBinding) =>
    status.unavailable ? (t.sources.unavailable[status.unavailable.reason] ?? t.sources.unavailableOther)
    : status.paused ? t.sources.paused
    : [status.checked_at ? '' : t.sources.looking, status.photos || status.checked_at ? t.sources.photos(status.photos) : '', status.waiting ? t.sources.waiting(status.waiting) : ''].filter(Boolean).join(', ');
</script>

<!-- It is here from the start, so that the keyboard can go on from it as soon as there is something. -->
<section class={['coming', { some: sources.length }]} aria-labelledby={sources.length ? `${id}-coming` : undefined} tabindex="-1" bind:this={coming}>
  {#if sources.length}
    <h2 id="{id}-coming">{words.coming}</h2>
    <ul>
      {#each sources as source (source.id)}
        {@const { name, place } = describeSource(source)}
        <li>
          <Icon name={source.kind === 'nextcloud_dav' ? 'cloud' : 'folder'} />
          <p><strong>{name}</strong> <span>{place}</span></p>
          <p class="far">{progress(source)}</p>
        </li>
      {/each}
    </ul>
  {/if}
</section>
{#if some}<div class="actions"><a class="primary-action" href={next}>{t.setup.next}</a></div>{/if}

{#if sources.length}<h2 class="elsewhere">{words.elsewhere}</h2>{/if}
<div class="ways">
  {#each ways as way (way)}
    <section aria-labelledby="{id}-{way}">
      <h3>
        <button type="button" aria-expanded={open === way} aria-controls="{id}-{way}-how" onclick={() => (open = open === way ? undefined : way)}>
          <Icon name={icons[way]} />
          <span><strong id="{id}-{way}">{words[way].name}</strong><small>{words[way].help}</small></span>
          <Icon name="right" />
        </button>
      </h3>
      <div class="how" id="{id}-{way}-how" hidden={open !== way}>
        {#if open === way}
          {#if way === 'nextcloud'}<FromNextcloud {auth} onadded={added} />
          {:else if way === 'server'}<FromServer {auth} onadded={added} />
          {:else}
            <p>{words.drop}</p>
            <div class="actions"><button class="primary-action" type="button" onclick={() => (uploads.asking = { files: [] })}>{words.choose}</button></div>
          {/if}
        {/if}
      </div>
    </section>
  {/each}
</div>
{#if !some}<p><a class="without" href={next}>{words.without}</a></p>{/if}

<style>
  h2 {
    font-size: 18px;
  }

  .coming {
    display: none;
    padding: 20px;
    gap: 14px;
    border-radius: 12px;
    background: var(--panel);
    outline: 0;
  }

  .coming.some {
    display: grid;
  }

  ul {
    display: grid;
    margin: 0;
    padding: 0;
    gap: 14px;
    list-style: none;
  }

  li {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr);
    column-gap: 14px;
  }

  li p {
    grid-column: 2;
    overflow-wrap: anywhere;
  }

  li span,
  .far,
  small {
    color: var(--quiet);
  }

  .elsewhere {
    margin-top: 20px;
  }

  .ways {
    display: grid;
  }

  .ways > section {
    border-top: 1px solid var(--line);
  }

  .ways > section:last-child {
    border-bottom: 1px solid var(--line);
  }

  h3 {
    font: inherit;
    letter-spacing: normal;
  }

  h3 button {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr) auto;
    width: 100%;
    padding: 18px 8px;
    align-items: center;
    gap: 16px;
    text-align: start;
  }

  h3 button:hover {
    background: var(--panel);
  }

  h3 button :global(svg:first-child) {
    width: 28px;
    height: 28px;
    color: var(--thistle);
  }

  h3 button :global(svg:last-child) {
    width: 18px;
    color: var(--quiet);
  }

  h3 [aria-expanded='true'] :global(svg:last-child) {
    rotate: 90deg;
  }

  h3 strong,
  h3 small {
    display: block;
  }

  h3 strong {
    font: 600 18px/1.3 var(--title);
  }

  .how {
    display: grid;
    padding: 4px 8px 26px 52px;
    gap: 16px;
  }

  .without {
    color: var(--quiet);
  }

  @media (max-width: 600px) {
    .how {
      padding-inline: 0;
    }
  }
</style>
