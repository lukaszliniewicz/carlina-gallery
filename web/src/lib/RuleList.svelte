<!-- Every rule about what comes in, in the order in which they count. -->
<script lang="ts">
  import { mostRules, nameOf, ruleProblem, type Rules } from './folder-choice';
  import type { SourceSelectionAction, SourceSelectionDecision, SourceSelectionMatcher } from './sources';
  import { t } from './text';
  import Icon from './ui/Icon.svelte';

  let { rules = $bindable(), disabled = false, ask }: {
    rules: Rules;
    disabled?: boolean;
    ask?: (path: string) => Promise<SourceSelectionDecision>;
  } = $props();

  const kinds: SourceSelectionMatcher[] = ['prefix', 'exact', 'glob', 'regex'];
  const actions: SourceSelectionAction[] = ['exclude', 'include'];
  const id = $props.id();

  let action = $state<SourceSelectionAction>('exclude');
  let matcher = $state<SourceSelectionMatcher>('glob');
  let typed = $state('');
  let path = $state('');
  let answer = $state.raw<{ rules: Rules; path: string; text: string }>();
  /** An answer counts for the path and the rules that it is about. */
  const answered = $derived(answer?.rules === rules && answer.path === path ? answer.text : '');

  const put = (list: Rules['rules']) => (rules = { ...rules, rules: list });

  /** Paths begin with a slash. A pattern without one is meant for every folder. */
  function complete(pattern: string) {
    if (matcher === 'regex' || pattern.startsWith('/')) return pattern;
    return (matcher === 'glob' ? '/**/' : '/') + pattern;
  }

  function add() {
    if (!typed.trim() || rules.rules.length >= mostRules) return;
    put([...rules.rules, { action, matcher, pattern: complete(typed.trim()) }]);
    typed = '';
  }

  function move(index: number, by: number) {
    const list = [...rules.rules];
    list.splice(index + by, 0, ...list.splice(index, 1));
    put(list);
  }

  async function tryPath() {
    if (!ask || !path.trim()) return;
    const about = { rules, path };
    const asked = path.trim();
    let text: string;
    try {
      const { included, general_included, winning_rule } = await ask(asked.startsWith('/') ? asked : `/${asked}`);
      text = general_included === false ? t.rules.notInGallery : t.rules.answer(included, winning_rule && winning_rule.ordinal + 1);
    } catch (error) {
      text = ruleProblem(error) ?? t.common.loadProblem;
    }
    if (about.rules === rules && about.path === path) answer = { ...about, text };
  }

  const onEnter = (action: () => void) => (event: KeyboardEvent) => {
    if (event.key !== 'Enter') return;
    event.preventDefault();
    action();
  };
</script>

<div class="rules">
  <p>{t.rules.help}</p>
  {#if rules.case_mode === 'folded'}<p>{t.rules.folded}</p>{/if}
  <div class="field">
    <label for="{id}-others">{t.rules.others}</label>
    <select id="{id}-others" {disabled} value={rules.default_action} onchange={(event) => { rules = { ...rules, default_action: event.currentTarget.value as SourceSelectionAction }; }}>
      {#each ['include', 'exclude'] as const as one (one)}<option value={one}>{t.rules.actions[one]}</option>{/each}
    </select>
  </div>
  {#if rules.rules.length}
    <ol aria-label={t.rules.list}>
      {#each rules.rules as rule, index (index)}
        {@const name = nameOf(rule)}
        <li>
          <span><strong>{t.rules.actions[rule.action]}</strong> {name ? t.rules.name : t.rules.patterns[rule.matcher]} <code>{name ?? rule.pattern}</code></span>
          <span class="buttons">
            <button type="button" class="up" disabled={disabled || index === 0} aria-label={t.rules.up(index + 1)} onclick={() => move(index, -1)}><Icon name="right" /></button>
            <button type="button" class="down" disabled={disabled || index === rules.rules.length - 1} aria-label={t.rules.down(index + 1)} onclick={() => move(index, 1)}><Icon name="right" /></button>
            <button type="button" {disabled} aria-label={t.rules.remove(index + 1)} onclick={() => put(rules.rules.filter((_, other) => other !== index))}><Icon name="close" /></button>
          </span>
        </li>
      {/each}
    </ol>
  {/if}
  <div class="new" role="group" aria-label={t.rules.fresh}>
    <div class="field">
      <label for="{id}-action">{t.rules.what}</label>
      <select id="{id}-action" bind:value={action} {disabled}>{#each actions as one (one)}<option value={one}>{t.rules.actions[one]}</option>{/each}</select>
    </div>
    <div class="field">
      <label for="{id}-kind">{t.rules.kind}</label>
      <select id="{id}-kind" bind:value={matcher} {disabled}>{#each kinds as one (one)}<option value={one}>{t.rules.kinds[one]}</option>{/each}</select>
    </div>
    <div class="field wide">
      <label for="{id}-pattern">{t.rules.patterns[matcher]}</label>
      <input
        id="{id}-pattern" bind:value={typed} {disabled} autocomplete="off" autocapitalize="off" spellcheck="false" maxlength="1000" aria-describedby="{id}-hint" onkeydown={onEnter(add)}
      />
      <small id="{id}-hint">{t.rules.hints[matcher]}</small>
    </div>
    <button class="secondary-action" type="button" disabled={disabled || !typed.trim() || rules.rules.length >= mostRules} onclick={add}>{t.rules.add}</button>
  </div>
  {#if ask}
    <div class="field">
      <label for="{id}-path">{t.rules.tryPath}</label>
      <div class="try">
        <input id="{id}-path" bind:value={path} {disabled} placeholder="/2024/Hel/beach.jpg" autocomplete="off" autocapitalize="off" spellcheck="false" onkeydown={onEnter(tryPath)} />
        <button class="secondary-action" type="button" disabled={disabled || !path.trim()} onclick={tryPath}>{t.rules.tryIt}</button>
      </div>
      <p role="status">{answered}</p>
    </div>
  {/if}
</div>

<style>
  .rules {
    display: grid;
    padding: 6px 0 10px;
    gap: 16px;
    justify-items: start;
  }

  .field {
    width: 100%;
  }

  p {
    max-width: 68ch;
  }

  ol {
    width: 100%;
    margin: 0;
    padding: 0;
    list-style: none;
    counter-reset: rule;
  }

  li {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 6px 0;
    gap: 12px;
    border-top: 1px solid var(--line);
    counter-increment: rule;
  }

  li:last-child {
    border-bottom: 1px solid var(--line);
  }

  li > span:first-child::before {
    content: counter(rule) '. ';
  }

  code {
    font: 15px/1.5 ui-monospace, 'Cascadia Mono', Menlo, monospace;
    overflow-wrap: anywhere;
  }

  .buttons {
    display: flex;
    flex: none;
  }

  .buttons button {
    display: grid;
    width: 44px;
    height: 44px;
    place-items: center;
  }

  .buttons button:disabled {
    opacity: 0.35;
  }

  .buttons :global(svg) {
    width: 18px;
  }

  .up :global(svg) {
    rotate: -90deg;
  }

  .down :global(svg) {
    rotate: 90deg;
  }

  .new {
    display: grid;
    width: 100%;
    gap: 12px;
    grid-template-columns: 1fr 1fr;
    justify-items: start;
  }

  .wide {
    grid-column: 1 / -1;
  }

  .try {
    display: flex;
    width: 100%;
    gap: 8px;
  }

  .try input {
    flex: 1;
    min-width: 0;
  }

  @media (max-width: 600px) {
    .new {
      grid-template-columns: 1fr;
    }
  }
</style>
