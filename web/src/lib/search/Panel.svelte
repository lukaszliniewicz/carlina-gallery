<!-- All that a search can be about, in one window. What somebody chooses here becomes labels above the photos, as with the field in the bar. -->
<script lang="ts">
  import { onMount, untrack } from 'svelte';
  import { shortly } from '../arrivals/duration';
  import { suggestions, type Suggestion } from '../photos/changes';
  import { lookingModels, type LookingModel } from '../photos/looks';
  import { questionIn } from '../photos/question';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import Icon from '../ui/Icon.svelte';
  import { showSearchHelp } from './Help.svelte';
  import { addressOf, filterOf, iconOf, learnNames, leavesOut, nameOf, remember, starred, turned, types, type Condition, type Manner, type Named } from './labels';
  import { keepUsual, usual } from './usual';

  let { typed, conditions, favourites, manner, onsearch, onclose }: {
    /** What is in the field of the bar */
    typed: string;
    /** What the photos on the page have in common */
    conditions: Condition[];
    favourites: boolean;
    manner: Manner;
    onsearch: (conditions: Condition[], favourites: boolean, manner: Manner) => void;
    onclose: () => void;
  } = $props();

  const before = usual();
  const ticks = ['no-place', 'recent'] as const satisfies Named[];

  // The window begins with what the page has. Whatever has no place of its own here stays a label.
  let left = untrack(() => conditions);
  function take(fits: (condition: Condition) => boolean) {
    const found = left.findLast(fits);
    left = left.filter((other) => other !== found);
    return found;
  }
  const words = untrack(() => take(([kind]) => kind === 'meaning' || kind === 'words'));
  let text = $state(untrack(() => typed) || (words?.[1] ?? ''));
  let where = $state<'meaning' | 'words'>(words ? (words[0] as 'words') : (before?.in ?? 'meaning'));
  const [first = '', last = ''] = take(([kind, value]) => kind === 'taken' && value.includes('..'))?.[1].split('..') ?? [];
  let from = $state(first);
  let until = $state(last);
  let stars = $state(take(([kind, value]) => kind === 'is' && (starred as readonly string[]).includes(value))?.[1] ?? '');
  let type = $state(take(([kind, value]) => kind === 'type' || (kind === 'is' && value === 'raw'))?.[1] ?? '');
  let library = $state(take(([kind]) => kind === 'library')?.[1] ?? '');
  let ticked = $state<string[]>(ticks.filter((name) => take(([kind, value]) => kind === 'is' && value === name)));
  let liked = $state(untrack(() => favourites));
  let filters = $state.raw(left);

  /** The server has said the names of all labels that the window began with. */
  let learned = $state(false);

  let finding = $state('');
  let found = $state.raw<Suggestion[]>([]);
  /** Whether a model knows what the photos show. Until somebody knows better, it does. */
  let knowing = $state(true);
  let models = $state.raw<LookingModel[]>([]);
  let chosen = $state(untrack(() => manner.with) ?? before?.with ?? '');
  /** How many photos a model should look at again, 0 for none. */
  let look = $state(untrack(() => (words ? manner.look : before?.look)) ?? 0);
  let always = $state(!!before);

  const model = $derived(models.find(({ key }) => key === chosen) ?? models[0]);
  /** Another model, or the same one on another day, has other numbers. Then it is the nearest. */
  const level = $derived(look && model ? model.levels.reduce((best, one) => (Math.abs(one.photos - look) < Math.abs(best.photos - look) ? one : best)).photos : 0);
  const showing = $derived(knowing && where === 'meaning');
  const libraries = session.current && session.current.memberships.length > 1 ? session.current.memberships : [];

  /** Without the text, because nobody can say quickly how many photos fit it. */
  const only = $derived<Condition[]>([
    ...filters,
    ...(from || until ? [['taken', `${from}..${until}`] satisfies Condition] : []),
    ...(stars ? [['is', stars] satisfies Condition] : []),
    ...(type ? [(type === 'raw' ? ['is', type] : ['type', type]) satisfies Condition] : []),
    ...(library ? [['library', library] satisfies Condition] : []),
    ...ticked.map((name): Condition => ['is', name])
  ]);
  const others = $derived(found.flatMap((one) => {
    const condition = filterOf(one.condition);
    return condition && !filters.some((other) => String(other) === String(condition)) ? [{ ...one, condition }] : [];
  }));

  onMount(() => {
    const under = new AbortController();
    // The word stands for any text.
    suggestions('photo', { kind: 'meaning' }, under.signal).then((some) => (knowing = some.length > 0), () => undefined);
    lookingModels(under.signal).then((some) => (models = some.filter(({ levels }) => levels.length)), () => undefined);
    void learnNames(filters, under.signal).then(() => {
      filters = [...filters];
      learned = true;
    }, () => undefined);
    return () => under.abort();
  });

  $effect(() => {
    const wanted = finding.trim();
    const { selection } = questionIn(`?${liked ? 'favourites' : ''}${addressOf('', only).replace('?', '&')}`);
    const under = new AbortController();
    const soon = setTimeout(async () => {
      try {
        found = (await suggestions(wanted, { selection }, under.signal)).filter(({ kind }) => kind !== 'meaning');
        found.forEach(remember);
      } catch {
        if (!under.signal.aborted) found = [];
      }
    }, wanted ? 150 : 0);
    return () => {
      clearTimeout(soon);
      under.abort();
    };
  });

  function add(condition: Condition) {
    filters = [...filters, condition];
    finding = '';
  }

  /** Puts another condition in the place of this one, or nothing. */
  function instead(condition: Condition, other?: Condition) {
    filters = filters.filter((one) => String(one) !== String(other)).flatMap((one) => (one !== condition ? [one] : other ? [other] : []));
  }

  function enter(event: KeyboardEvent) {
    if (event.key !== 'Enter' || !finding.trim()) return;
    event.preventDefault();
    if (others[0]) add(others[0].condition);
  }

  function clear() {
    text = finding = from = until = stars = type = library = '';
    filters = ticked = [];
    liked = false;
    look = 0;
  }

  function submit(event: SubmitEvent) {
    event.preventDefault();
    const again: Manner = showing && level ? { look: level, ...(models.length > 1 && { with: model.key }) } : {};
    if (always) keepUsual({ in: showing ? 'meaning' : 'words', ...again });
    else if (before) keepUsual();
    const wanted = text.trim();
    onsearch([...(wanted ? [[showing ? 'meaning' : 'words', wanted] satisfies Condition] : []), ...only], liked, { ...(showing && manner.order && { order: manner.order }), ...again });
  }
</script>

<Dialog title={t.search.title} wide {onclose}>
  <form onsubmit={submit}>
    <div class="field">
      <label for="wanted">{t.panel.text}</label>
      <!-- svelte-ignore a11y_autofocus -->
      <input id="wanted" bind:value={text} type="search" maxlength="200" autocomplete="off" enterkeyhint="search" autofocus />
    </div>
    {#if knowing}
      <div class="grid wider">
        <div class="field">
          <label for="where">{t.panel.where}</label>
          <select id="where" bind:value={where}>
            <option value="meaning">{t.panel.meaning}</option>
            <option value="words">{t.panel.words}</option>
          </select>
        </div>
        {#if showing && model}
          <div class="field">
            <label for="look">{t.panel.thoroughly}</label>
            <select id="look" value={level} onchange={(event) => (look = Number(event.currentTarget.value))}>
              <option value={0}>{t.panel.atOnce}</option>
              {#each model.levels as { photos, seconds } (photos)}<option value={photos}>{t.panel.again(photos, shortly(seconds))}</option>{/each}
            </select>
          </div>
          {#if level && models.length > 1}
            <div class="field">
              <label for="with">{t.panel.model}</label>
              <select id="with" value={model.key} onchange={(event) => (chosen = event.currentTarget.value)}>
                {#each models as { key, name } (key)}<option value={key}>{name}</option>{/each}
              </select>
            </div>
          {/if}
        {/if}
      </div>
    {/if}

    <fieldset class="only">
      <legend>{t.panel.only}</legend>
      {#if filters.length}
        <div class="pills">
          {#each filters as condition (String(condition))}
            {@const known = nameOf(condition, learned ? t.search.gone : undefined)}
            {@const name = known ?? (learned ? t.search.gone : '…')}
            {@const other = turned(condition)}
            <div class="chosen" class:out={leavesOut(condition)}>
              {#if other && known}
                <button type="button" title={leavesOut(condition) ? t.search.bringBack : t.search.leaveOut} onclick={() => instead(condition, other)}><Icon name={iconOf(condition)} /><span>{name}</span></button>
              {:else}<div><Icon name={iconOf(condition)} /><span>{name}</span></div>{/if}
              <button class="away" type="button" aria-label={t.search.remove(name)} onclick={() => instead(condition)}><Icon name="close" /></button>
            </div>
          {/each}
        </div>
      {/if}
      <div class="field">
        <label for="filter">{t.panel.filter}</label>
        <input id="filter" bind:value={finding} maxlength="100" autocomplete="off" onkeydown={enter} />
      </div>
      {#if others.length}
        <div class="pills">
          {#each finding.trim() ? others : others.slice(0, 6) as { condition, label } (String(condition))}
            <button type="button" onclick={() => add(condition)}><Icon name={iconOf(condition)} /><span>{nameOf(condition) ?? label}</span></button>
          {/each}
        </div>
      {:else if finding.trim()}<p class="hint">{t.panel.nothing}</p>{/if}
      <div class="grid">
        <div class="field"><label for="from">{t.panel.from}</label><input id="from" type="date" bind:value={from} max={until || undefined} /></div>
        <div class="field"><label for="until">{t.panel.until}</label><input id="until" type="date" bind:value={until} min={from || undefined} /></div>
        <div class="field">
          <label for="stars">{t.panel.stars}</label>
          <select id="stars" bind:value={stars}>
            <option value="">{t.panel.any}</option>
            {#each starred as name, index (name)}<option value={name}>{t.panel.orMore(index + 1)}</option>{/each}
          </select>
        </div>
        <div class="field">
          <label for="type">{t.panel.type}</label>
          <select id="type" bind:value={type}>
            <option value="">{t.panel.any}</option>
            {#each Object.entries(types) as [value, name] (value)}<option {value}>{name}</option>{/each}
            <option value="raw">RAW</option>
          </select>
        </div>
        {#if libraries.length}
          <div class="field">
            <label for="library">{t.photo.library}</label>
            <select id="library" bind:value={library}>
              <option value="">{t.panel.any}</option>
              {#each libraries as { library_id, library_name } (library_id)}<option value={library_id}>{library_name}</option>{/each}
            </select>
          </div>
        {/if}
      </div>
      <div class="row">
        <label class="choice"><input type="checkbox" bind:checked={liked} /><span>{t.pages.favourites}</span></label>
        {#each ticks as name (name)}
          <label class="choice"><input type="checkbox" value={name} bind:group={ticked} /><span>{t.search.named[name]}</span></label>
        {/each}
      </div>
    </fieldset>

    <div class="actions">
      <button class="primary-action" type="submit">{t.search.title}</button>
      <button class="secondary-action" type="button" onclick={clear}>{t.panel.clear}</button>
      <label class="choice" title={t.panel.alwaysHelp}><input type="checkbox" bind:checked={always} /><span>{t.panel.always}</span></label>
      <button class="text-action" type="button" onclick={showSearchHelp}>{t.searchHelp.title}</button>
    </div>
  </form>
</Dialog>

<style>
  form {
    display: grid;
    gap: 18px;
  }

  .only {
    display: grid;
    padding-top: 18px;
    gap: 14px;
    border-top: 1px solid var(--line);
  }

  .only legend {
    float: left;
    padding: 0;
  }

  .row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 4px 24px;
  }

  .choice {
    align-items: center;
    min-height: 44px;
    gap: 10px;
  }

  .choice input {
    margin: 0;
  }

  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(150px, 1fr));
    gap: 14px;
  }

  .grid .field {
    justify-items: stretch;
  }

  .wider {
    grid-template-columns: repeat(auto-fit, minmax(210px, 1fr));
  }

  /* They stay in sight, however much there is above them. */
  .actions {
    position: sticky;
    bottom: 0;
    margin: 0 -20px -20px;
    padding: 12px 20px;
    border-top: 1px solid var(--line);
    background: var(--ground);
  }

  .actions .choice {
    margin-left: auto;
  }

  .pills {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }

  .pills button,
  .chosen > div {
    display: inline-flex;
    align-items: center;
    min-width: 0;
    max-width: 100%;
    min-height: 40px;
    padding: 0 14px;
    gap: 8px;
    border-radius: 20px;
    background: var(--panel);
  }

  .pills button:hover {
    background: var(--press);
  }

  .chosen {
    display: inline-flex;
    max-width: 100%;
    border-radius: 20px;
    color: var(--thistle);
    background: var(--thistle-soft);
    font-weight: 600;
  }

  .out {
    color: inherit;
    background: var(--panel);
  }

  .pills .chosen > * {
    padding-right: 6px;
    border-radius: 20px 0 0 20px;
    color: inherit;
    background: none;
    font-weight: inherit;
  }

  .pills .chosen .away {
    flex: none;
    justify-content: center;
    width: 38px;
    padding: 0;
    border-radius: 0 20px 20px 0;
  }

  .pills .chosen button:hover {
    background: var(--press);
  }

  .pills span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .pills :global(svg) {
    width: 16px;
    height: 16px;
  }
</style>
