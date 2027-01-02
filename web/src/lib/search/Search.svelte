<!-- The search in the bar. What somebody picks becomes a label above the photos, and can be combined with others. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { suggestions, type Suggestion } from '../photos/changes';
  import { questionIn } from '../photos/question';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Icon, { type IconName } from '../ui/Icon.svelte';
  import { addressOf, conditionOf, conditionsIn, iconOf, mannerIn, nameOf, names, remember, turned, type Condition, type Manner } from './labels';
  import Panel from './Panel.svelte';
  import { usual } from './usual';

  /** Two folders or albums can have the same name, so each choice has a key of its own. */
  type Choice = { key: string; icon: IconName; label: string; photos?: number; go: () => string };

  let text = $state('');
  let open = $state(false);
  /** The choice that the arrows have reached. It stays the same one when others come before it. */
  let reached = $state<string>();
  let answer = $state.raw<{ text: string; suggestions: Suggestion[] }>();
  let field = $state<HTMLInputElement>();
  let form = $state<HTMLFormElement>();
  /** The window with everything that a search can be about */
  let choosing = $state(false);
  let always = $state.raw(usual());

  const wanted = $derived(text.trim());
  // Labels are added to the photos that are on the page. From any other page, the search is in all photos.
  const here = $derived(['/', '/favourites'].includes(page.url.pathname) ? page.url.pathname : '/');
  // The page of a person has only their photos, so the search goes on with these.
  const about = $derived(/^\/people\/([^/]+)$/.exec(page.url.pathname)?.[1]);
  const present = $derived<Condition[]>(about ? [['person', about]] : here === page.url.pathname ? conditionsIn(page.url.search) : []);
  const collecting = $derived(page.url.searchParams.get('for'));
  const manner = $derived<Manner>(here === page.url.pathname ? mannerIn(page.url.search) : {});
  const more = (condition: Condition) => () => {
    // A photo cannot have something and be without it.
    const conditions = [...present.filter((other) => ![condition, turned(condition)].some((one) => String(one) === String(other))), condition];
    // What somebody always wants is for a new search. The one on the page has a way of its own.
    return addressOf(here, conditions, collecting, condition[0] === 'meaning' && always ? { look: always.look, with: always.with, ...manner } : manner);
  };

  /** With only one, there is nothing to tell apart. */
  const libraries = $derived(session.current && session.current.memberships.length > 1 ? session.current.memberships : []);

  const folded = (words: string) => words.normalize('NFD').replace(/\p{Mn}/gu, '').toLowerCase();
  // Until the answer for these words has come, the last one helps as far as it fits.
  const fitting = $derived((answer?.suggestions ?? []).filter(({ kind, label }) => answer?.text === wanted || (kind !== 'meaning' && folded(label).includes(folded(wanted)))));
  /** The text itself, first in the way in which somebody always searches. Then it does not have to wait for an answer. */
  const writtenOrShown = $derived.by(() => {
    const first = always?.in === 'meaning';
    const written = { kind: 'words' as const, label: t.search.words(wanted) };
    const shown = first || fitting.some(({ kind }) => kind === 'meaning') ? [{ kind: 'meaning' as const, label: t.search.showing(wanted) }] : [];
    return first ? [...shown, written] : [written, ...shown];
  });
  const choices = $derived<Choice[]>([
    ...(wanted ? writtenOrShown.map(({ kind, label }): Choice => ({ key: kind, icon: iconOf([kind, wanted]), label, go: more([kind, wanted]) })) : []),
    ...fitting.filter(({ kind }) => kind !== 'meaning').flatMap(({ kind, label, photos, condition }): Choice[] => {
      if (kind === 'album') return collecting ? [] : [{ key: `album ${condition.album}`, icon: 'album', label, photos, go: () => `/albums/${condition.album}` }];
      const found = conditionOf(condition);
      return found ? [{ key: String(found), icon: iconOf(found), label: nameOf(found) ?? (found[0] === 'uploader' ? t.search.addedBy(label) : label), photos, go: more(found) }] : [];
    }),
    ...libraries.filter(({ library_name }) => (wanted ? folded(library_name).includes(folded(wanted)) : !present.length))
      .map(({ library_id, library_name }): Choice => ({ key: `library ${library_id}`, icon: iconOf(['library', library_id]), label: t.search.allIn(library_name), go: more(['library', library_id]) })),
    ...names.filter((name) => (wanted ? folded(t.search.named[name]).includes(folded(wanted)) : name === 'recent' && !present.length))
      .map((name): Choice => ({ key: `is ${name}`, icon: iconOf(['is', name]), label: t.search.named[name], go: more(['is', name]) }))
  ]);

  const at = $derived(choices.findIndex(({ key }) => key === reached));

  $effect(() => {
    if (!open) return;
    const words = wanted;
    const { selection } = questionIn(`${addressOf('', present) || '?'}${here === '/favourites' ? '&favourites' : ''}`);
    const under = new AbortController();
    const soon = setTimeout(async () => {
      try {
        const found = await suggestions(words, { selection }, under.signal);
        found.forEach(remember);
        answer = { text: words, suggestions: found };
      } catch {
        if (!under.signal.aborted) answer = undefined;
      }
    }, words ? 120 : 0);
    return () => {
      clearTimeout(soon);
      under.abort();
    };
  });

  function pick(choice: Choice) {
    const address = choice.go();
    text = '';
    close();
    field?.blur();
    void goto(address);
  }

  function choose(conditions: Condition[], favourites: boolean, how: Manner) {
    choosing = false;
    always = usual();
    text = '';
    void goto(addressOf(favourites ? '/favourites' : '/', conditions, favourites ? null : collecting, how));
  }

  function close() {
    open = false;
    reached = undefined;
  }

  function submit(event: SubmitEvent) {
    event.preventDefault();
    const choice = choices[at] ?? (wanted ? choices[0] : undefined);
    if (choice) pick(choice);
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
      if (open && text) text = '';
      else field?.blur();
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
  bind:this={form} role="search" onsubmit={submit}
  onfocusout={({ relatedTarget }) => { if (!(relatedTarget instanceof Node && form?.contains(relatedTarget))) close(); }}
>
  <label>
    <Icon name="search" />
    <span class="sr-only">{t.search.title}</span>
    <input
      bind:this={field} bind:value={text} type="search" placeholder={t.search.placeholder} autocomplete="off" enterkeyhint="search" maxlength="200"
      role="combobox" aria-expanded={open && choices.length > 0} aria-controls="found" aria-autocomplete="list"
      aria-activedescendant={at >= 0 ? `found-${at}` : undefined} onfocus={() => (open = true)} oninput={() => { open = true; reached = undefined; }} onkeydown={keys}
    />
  </label>
  <!-- The field keeps the keyboard until the window is there. On a phone it would be gone before the click. -->
  <button type="button" aria-label={t.panel.open} title={t.panel.open} aria-haspopup="dialog" onpointerdown={(event) => event.preventDefault()} onclick={() => { close(); choosing = true; }}><Icon name="choices" /></button>
  {#if open && choices.length}
    <ul id="found" role="listbox" aria-label={t.search.found}>
      {#each choices as choice, index (choice.key)}
        <!-- The field keeps the keyboard, and says which one is chosen. -->
        <!-- svelte-ignore a11y_click_events_have_key_events -->
        <li
          id="found-{index}" role="option" aria-selected={index === at} tabindex="-1"
          onpointerdown={(event) => event.preventDefault()} onclick={() => pick(choice)}
        ><Icon name={choice.icon} /><span>{choice.label}</span>{#if choice.photos}<small>{t.photos.count(choice.photos)}</small>{/if}</li>
      {/each}
    </ul>
  {/if}
</form>
{#if choosing}<Panel typed={wanted} conditions={present} favourites={here === '/favourites'} {manner} onsearch={choose} onclose={() => (choosing = false)} />{/if}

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

  button {
    position: absolute;
    inset: 1px 1px auto auto;
    display: grid;
    width: 44px;
    height: 44px;
    border-radius: 8px;
    color: var(--quiet);
    place-items: center;
  }

  button:hover {
    color: var(--ink);
    background: var(--press);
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

  input::placeholder {
    color: var(--quiet);
    opacity: 1;
  }

  ul {
    position: absolute;
    inset: 52px 0 auto;
    z-index: 1;
    max-height: calc(100dvh - 90px);
    margin: 0;
    padding: 6px;
    overflow-y: auto;
    border: 1px solid var(--line);
    border-radius: 8px;
    background: var(--ground);
    box-shadow: var(--shade);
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

    form:not(:focus-within) button {
      display: none;
    }

    form:focus-within {
      position: absolute;
      inset: 7px 8px;
      z-index: 2;
      max-width: none;
    }

    form:focus-within label {
      width: 100%;
      padding: 0 48px 0 11px;
      background: var(--panel);
    }

    form:focus-within input {
      flex: 1;
    }
  }
</style>
