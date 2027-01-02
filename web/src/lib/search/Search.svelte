<!--
  The search in the bar. What somebody picks becomes a label above the photos, and can be combined with others.
  A line with conditions, such as `person:John -camera:Xiaomi`, stays in the field until Enter makes all its labels at once.
-->
<script lang="ts">
  import { tick } from 'svelte';
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { suggestions, type Suggestion } from '../photos/changes';
  import { questionIn } from '../photos/question';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Icon, { type IconName } from '../ui/Icon.svelte';
  import { showSearchHelp } from './Help.svelte';
  import { addressOf, conditionOf, conditionsIn, filterOf, iconOf, mannerIn, nameOf, names as shortcuts, remember, turned, type Condition, type Manner } from './labels';
  import { besideOr, besides, choicesFor, folded, inQuotes, inWords, kindFor, Names, piecesIn, read, wordOf, type Piece, type Reading, type Word } from './line';
  import Panel from './Panel.svelte';
  import { usual } from './usual';

  /** Two folders or albums can have the same name, so each choice has a key of its own. */
  type Choice = { key: string; icon: IconName; label: string; photos?: number; act: () => void; whole?: boolean };

  let text = $state('');
  let open = $state(false);
  /** The choice that the arrows have reached. It stays the same one when others come before it. */
  let reached = $state<string>();
  let answer = $state.raw<{ text: string; kind?: string; suggestions: Suggestion[] }>();
  let field = $state<HTMLInputElement>();
  let form = $state<HTMLFormElement>();
  /** The window with everything that a search can be about */
  let choosing = $state(false);
  let always = $state.raw(usual());
  /** What the window begins with, if somebody has typed conditions before */
  let handed = $state.raw<Reading>();
  /** Where somebody writes in the field */
  let cursor = $state(0);
  let reading = $state.raw<Reading & { line: string }>();
  let problem = $state<string>();
  /** Whether a model knows what the photos show */
  let knowing = $state<boolean>();
  let announced = $state('');

  const wanted = $derived(text.trim());
  // Labels are added to the photos that are on the page. From any other page, the search is in all photos.
  const here = $derived(['/', '/favourites'].includes(page.url.pathname) ? page.url.pathname : '/');
  // The page of a person has only their photos, so the search goes on with these.
  const about = $derived(/^\/people\/([^/]+)$/.exec(page.url.pathname)?.[1]);
  const present = $derived<Condition[]>(about ? [['person', about]] : here === page.url.pathname ? conditionsIn(page.url.search) : []);
  const collecting = $derived(page.url.searchParams.get('for'));
  const manner = $derived<Manner>(here === page.url.pathname ? mannerIn(page.url.search) : {});
  /** The labels of the page with others. A photo cannot have something and be without it. */
  const together = (added: Condition[]) =>
    [...present.filter((other) => !added.flatMap((one) => [one, turned(one)]).some((one) => String(one) === String(other))), ...added];
  // What somebody always wants is for a new search. The one on the page has a way of its own.
  const addressWith = (added: Condition[]) =>
    addressOf(here, together(added), collecting, always && added.some(([kind]) => kind === 'meaning') ? { look: always.look, with: always.with, ...manner } : manner);
  const more = (condition: Condition) => () => leave(addressWith([condition]));

  /** With only one, there is nothing to tell apart. */
  const libraries = $derived(session.current && session.current.memberships.length > 1 ? session.current.memberships : []);

  const names = new Names(async (kind, name) => {
    const found = await suggestions(name, { kind });
    found.forEach(remember);
    return found;
  });
  const pieces = $derived(piecesIn(text));
  const typed = $derived(pieces.some(({ word }) => word));
  /** The piece in which somebody writes */
  const active = $derived(typed ? pieces.find(({ word, from, at, to, closed }) => cursor >= (word ? at : from) && (closed ? cursor < to : cursor <= to)) : undefined);
  /** For what there can be suggestions */
  const sought = $derived(!typed ? { text: wanted } : active && (active.word ? kindFor(active.word) && { text: active.value, kind: kindFor(active.word) } : { text: active.value }));

  // Until the answer for these words has come, the last one helps as far as it fits.
  const fitting = $derived(!sought || answer?.kind !== sought.kind ? [] : (answer?.suggestions ?? []).filter(({ kind, label }) =>
    answer?.text === sought.text || (kind !== 'meaning' && folded(label).includes(folded(sought.text)))));
  /** The ways to look for a text, first the one in which somebody always searches. Then it does not have to wait for an answer. */
  const ways = $derived.by((): ('words' | 'meaning')[] => {
    if (always?.in === 'meaning') return ['meaning', 'words'];
    return (typed ? knowing : fitting.some(({ kind }) => kind === 'meaning')) ? ['words', 'meaning'] : ['words'];
  });
  const textIn = (way: 'words' | 'meaning', words: string) => (way === 'words' ? t.search.words(words) : t.search.showing(words));

  /** What Enter does with a line that has conditions. Until the names are known, it says what somebody has written. */
  const whole = $derived.by((): Choice[] => {
    // A line that is not finished or not clear cannot be searched.
    if (problem || pieces.some(({ word, value }) => word && !value)) return [];
    const unclear = reading?.line === text ? reading.problem : undefined;
    if (unclear && !(unclear.name && unclear.piece.from === active?.from)) return [];
    const done = reading?.line === text && !reading.problem ? reading : undefined;
    const conditions = done ? inWords(done.conditions) : pieces.filter(({ word, value }) => word && value).reduce((said, { word, value, not, or }) => {
      const condition = names.known(word!, value);
      const name = condition ? inWords([condition]) : value;
      return `${said}${!said ? '' : or ? ` ${t.search.or} ` : ', '}${not ? t.search.not(name) : name}`;
    }, '');
    const words = done ? done.text : pieces.filter(({ word }) => !word).map(({ value }) => value).join(' ');
    if (!conditions) return [];
    if (!words) return [{ key: 'whole', icon: 'search', label: t.search.finds(conditions), act: () => void search(), whole: true }];
    return ways.map((way) => ({ key: `whole ${way}`, icon: iconOf([way, words]), label: `${textIn(way, words)}: ${conditions}`, act: () => void search(way), whole: true }));
  });

  const forPiece = $derived<Choice[]>(!active ? [] : [
    ...(active.word ? choicesFor(active.word, active.value) : []).map(({ name, condition }): Choice =>
      ({ key: String(condition), icon: iconOf(condition), label: nameOf((active.not && turned(condition)) || condition) ?? name, act: () => void write(active, active.word!, name) })),
    ...fitting.flatMap((one): Choice[] => {
      const word = active.word ?? wordOf(one);
      const found = filterOf(one.condition);
      return word && found ? [{ key: String(found), icon: iconOf(found), label: nameOf(found) ?? one.label, photos: one.photos, act: () => void write(active, word, one.label, one) }] : [];
    })
  ]);

  const choices = $derived<Choice[]>(typed ? [...whole, ...forPiece] : [
    ...(wanted ? ways.map((way): Choice => ({ key: way, icon: iconOf([way, wanted]), label: textIn(way, wanted), act: more([way, wanted]) })) : []),
    ...fitting.filter(({ kind }) => kind !== 'meaning').flatMap(({ kind, label, photos, condition }): Choice[] => {
      if (kind === 'album') return collecting ? [] : [{ key: `album ${condition.album}`, icon: 'album', label, photos, act: () => leave(`/albums/${condition.album}`) }];
      const found = conditionOf(condition);
      return found ? [{ key: String(found), icon: iconOf(found), label: nameOf(found) ?? (found[0] === 'uploader' ? t.search.addedBy(label) : label), photos, act: more(found) }] : [];
    }),
    ...libraries.filter(({ library_name }) => (wanted ? folded(library_name).includes(folded(wanted)) : !present.length))
      .map(({ library_id, library_name }): Choice => ({ key: `library ${library_id}`, icon: iconOf(['library', library_id]), label: t.search.allIn(library_name), act: more(['library', library_id]) })),
    ...shortcuts.filter((name) => (wanted ? folded(t.search.named[name]).includes(folded(wanted)) : name === 'recent' && !present.length))
      .map((name): Choice => ({ key: `is ${name}`, icon: iconOf(['is', name]), label: t.search.named[name], act: more(['is', name]) }))
  ]);

  const at = $derived(choices.findIndex(({ key }) => key === reached));

  $effect(() => {
    if (!open || !sought) return;
    const { text: words, kind } = sought;
    // What is to be left out does not have to be in these photos.
    const alike = besideOr(pieces, active);
    const others = pieces.flatMap((piece): Condition[] => {
      const known = !alike.includes(piece) && piece.word ? names.known(piece.word, piece.value) : undefined;
      const wanted = known && piece.not ? turned(known) : known;
      return wanted ? [wanted] : [];
    });
    const within = active?.not ? [] : besides(active?.word, together(others));
    const { selection } = questionIn(`${addressOf('', within) || '?'}${here === '/favourites' ? '&favourites' : ''}`);
    const under = new AbortController();
    const soon = setTimeout(async () => {
      try {
        const found = await suggestions(words, { kind, selection }, under.signal);
        found.forEach(remember);
        answer = { text: words, kind, suggestions: found };
      } catch {
        if (!under.signal.aborted) answer = undefined;
      }
    }, words ? 120 : 0);
    return () => {
      clearTimeout(soon);
      under.abort();
    };
  });

  // A pause is long enough to look up the names, so that the first choice can say what it does.
  $effect(() => {
    if (!open || !typed) return;
    const line = text;
    const soon = setTimeout(() => void read(line, names).then((now) => (reading = { ...now, line }), () => undefined), 250);
    return () => clearTimeout(soon);
  });

  const asksForMeaning = $derived(open && typed && knowing === undefined && pieces.some(({ word }) => !word));
  $effect(() => {
    // The word stands for any text.
    if (asksForMeaning) suggestions('photo', { kind: 'meaning' }).then((some) => (knowing = some.length > 0), () => undefined);
  });

  // Whoever does not see the list hears how the line is understood, and not every letter.
  $effect(() => {
    const suggested = choices.length - (typed ? whole.length : 0);
    const says = open && wanted ? [typed && whole[0]?.label, t.search.suggested(suggested)].filter(Boolean).join('. ') : '';
    const later = setTimeout(() => (announced = says), 900);
    return () => clearTimeout(later);
  });

  function leave(address: string) {
    empty();
    close();
    field?.blur();
    void goto(address);
  }

  function empty() {
    text = '';
    problem = undefined;
    names.forget();
  }

  /** Puts a name into the line, in the place of what somebody has written of it. */
  async function write(piece: Piece, word: Word, name: string, suggestion?: Suggestion) {
    const own = suggestion ? names.choose(word, name, suggestion) : name;
    const before = text.slice(0, piece.from) + (piece.word ? text.slice(piece.from, piece.at) : `${t.search.typed[word]}:`) + inQuotes(own);
    text = `${before} ${text.slice(piece.to).trimStart()}`;
    problem = undefined;
    await writeAt(before.length + 1);
  }

  async function writeAt(place: number) {
    cursor = place;
    reached = undefined;
    open = true;
    await tick();
    field?.focus();
    field?.setSelectionRange(place, place);
  }

  /** What the line means. If that is not clear, it stays where it is, with a sentence about it. */
  async function understood(): Promise<Reading | undefined> {
    const line = text;
    let found: Reading;
    try {
      found = await read(line, names);
    } catch {
      problem = t.search.problems.failed;
      open = true;
      return;
    }
    if (text !== line) return; // Somebody writes on.
    if (!found.problem) return found;
    problem = found.problem.says;
    const { word, to, closed } = found.problem.piece;
    await writeAt(word && closed ? to - 1 : to);
  }

  /** Makes the labels of the line, all at once. */
  async function search(way = ways[0]) {
    const found = await understood();
    if (found && (found.conditions.length || found.text)) leave(addressWith([...(found.text ? [[way, found.text] satisfies Condition] : []), ...found.conditions]));
  }

  function choose(conditions: Condition[], favourites: boolean, how: Manner) {
    choosing = false;
    always = usual();
    empty();
    void goto(addressOf(favourites ? '/favourites' : '/', conditions, favourites ? null : collecting, how));
  }

  async function choosePrecisely() {
    const found = typed ? await understood() : undefined;
    if (typed && !found) return;
    handed = found;
    close();
    choosing = true;
  }

  const follow = () => (cursor = field?.selectionStart ?? text.length);

  function close() {
    open = false;
    reached = undefined;
  }

  function submit(event: SubmitEvent) {
    event.preventDefault();
    const choice = choices[at] ?? (wanted && !typed ? choices[0] : undefined);
    if (choice) choice.act();
    else if (typed) void search();
  }

  function keys(event: KeyboardEvent) {
    if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
      event.preventDefault();
      open = true;
      const step = event.key === 'ArrowDown' ? 1 : -1;
      // Before the first one is the text itself.
      const next = choices[((at + 1 + step + choices.length + 1) % (choices.length + 1)) - 1];
      reached = next?.key;
    } else if (event.key === 'Escape') {
      event.stopPropagation();
      // A long line is too much to lose with the list.
      if (text && !open) empty();
      else if (!text) field?.blur();
      close();
    }
  }

  function slash(event: KeyboardEvent) {
    if (event.key !== '/' || document.querySelector('dialog[open]')) return;
    if (event.target instanceof Element && event.target.closest('input, textarea, select')) return;
    event.preventDefault();
    field?.focus();
  }
</script>

<svelte:window onkeydown={slash} />

<form
  bind:this={form} role="search" class:writing={text} onsubmit={submit}
  onfocusout={({ relatedTarget }) => { if (!(relatedTarget instanceof Node && form?.contains(relatedTarget))) close(); }}
>
  <label>
    <Icon name="search" />
    <span class="sr-only">{t.search.title}</span>
    <input
      bind:this={field} bind:value={text} type="search" placeholder={t.search.placeholder} enterkeyhint="search" maxlength="500"
      autocomplete="off" autocapitalize="off" autocorrect="off" spellcheck="false"
      role="combobox" aria-expanded={open && choices.length > 0} aria-controls="found" aria-autocomplete="list"
      aria-activedescendant={at >= 0 ? `found-${at}` : undefined} aria-describedby={problem && 'search-problem'}
      onfocus={() => (open = true)} oninput={() => { open = true; reached = problem = undefined; follow(); }} onkeydown={keys} onkeyup={follow} onclick={follow}
    />
  </label>
  <!-- The field keeps the keyboard until the window is there. On a phone it would be gone before the click. -->
  {#if text}
    <button class="clear" type="button" aria-label={t.search.clear} title={t.search.clear} onpointerdown={(event) => event.preventDefault()} onclick={() => { empty(); field?.focus(); }}><Icon name="close" /></button>
  {/if}
  <button type="button" aria-label={t.panel.open} title={t.panel.open} aria-haspopup="dialog" onpointerdown={(event) => event.preventDefault()} onclick={choosePrecisely}><Icon name="choices" /></button>
  <p class="sr-only" aria-live="polite">{announced}</p>
  {#if open && (problem || choices.length)}
    <div class="below">
      {#if problem}<p id="search-problem" role="alert">{problem}</p>{/if}
      {#if choices.length}
        <ul id="found" role="listbox" aria-label={t.search.found}>
          {#each choices as choice, index (choice.key)}
            <!-- The field keeps the keyboard, and says which one is chosen. -->
            <!-- svelte-ignore a11y_click_events_have_key_events -->
            <li
              id="found-{index}" role="option" aria-selected={index === at} tabindex="-1" class:whole={choice.whole}
              onpointerdown={(event) => event.preventDefault()} onclick={choice.act}
            ><Icon name={choice.icon} /><span>{choice.label}</span>{#if choice.photos}<small>{t.photos.count(choice.photos)}</small>{/if}</li>
          {/each}
        </ul>
      {/if}
      <button class="help" type="button" onpointerdown={(event) => event.preventDefault()} onclick={() => { close(); showSearchHelp(); }}>{t.searchHelp.title}</button>
    </div>
  {/if}
</form>
{#if choosing}
  <Panel
    typed={handed ? handed.text : wanted} conditions={handed ? together(handed.conditions) : present} favourites={here === '/favourites'} {manner}
    onsearch={choose} onclose={() => (choosing = false)}
  />
{/if}

<style>
  form {
    position: relative;
    flex: 1;
    max-width: 600px;
  }

  label {
    display: flex;
    align-items: center;
    height: 46px;
    padding: 0 52px 0 14px;
    gap: 10px;
    border-radius: 8px;
    background: var(--panel);
    cursor: text;
  }

  label ~ button {
    position: absolute;
    inset: 1px 1px auto auto;
    display: grid;
    width: 44px;
    height: 44px;
    border-radius: 8px;
    color: var(--quiet);
    place-items: center;
  }

  .help {
    width: 100%;
    min-height: 44px;
    padding: 0 10px;
    border-top: 1px solid var(--line);
    color: var(--quiet);
    text-align: left;
  }

  .help:hover,
  label ~ button:hover {
    color: var(--ink);
    background: var(--press);
  }

  .clear {
    right: 45px;
  }

  .writing label {
    padding-right: 94px;
  }

  label:focus-within {
    outline: 3px solid var(--thistle);
  }

  input {
    flex: 1;
    height: 100%;
    padding: 0;
    border: 0;
    outline: 0;
    background: none;
    appearance: none;
  }

  input::-webkit-search-cancel-button {
    display: none;
  }

  input::placeholder {
    color: var(--quiet);
    opacity: 1;
  }

  .below {
    position: absolute;
    inset: 52px 0 auto;
    z-index: 1;
    max-height: calc(100dvh - 90px);
    padding: 6px;
    overflow-y: auto;
    border: 1px solid var(--line);
    border-radius: 8px;
    background: var(--ground);
    box-shadow: var(--shade);
  }

  .below p {
    margin: 0;
    padding: 8px 10px;
  }

  ul {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  li {
    display: flex;
    align-items: center;
    min-height: 44px;
    padding: 4px 10px;
    gap: 12px;
    border-radius: 6px;
    cursor: pointer;
  }

  li:hover,
  li[aria-selected='true'] {
    background: var(--panel);
  }

  li[aria-selected='true'] {
    outline: 2px solid var(--thistle);
    outline-offset: -2px;
  }

  li span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* It says what the whole line means, so all of it has to be there. */
  .whole span {
    white-space: normal;
  }

  li small {
    flex: none;
    margin-left: auto;
    color: var(--quiet);
  }

  /* An icon that becomes a field over the whole bar */
  @media (max-width: 700px) {
    form {
      position: static;
      flex: none;
      margin-left: auto;
    }

    label {
      width: 44px;
      padding: 0 11px;
      background: none;
      cursor: pointer;
    }

    input {
      width: 0;
      flex: none;
    }

    form:not(:focus-within, .writing) button {
      display: none;
    }

    form:is(:focus-within, .writing) {
      position: absolute;
      inset: 7px 8px;
      z-index: 2;
      max-width: none;
    }

    form:is(:focus-within, .writing) label {
      width: 100%;
      padding: 0 48px 0 11px;
      background: var(--panel);
    }

    form.writing label {
      padding-right: 92px;
    }

    form:is(:focus-within, .writing) input {
      flex: 1;
    }
  }
</style>
