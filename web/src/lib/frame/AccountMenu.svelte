<script lang="ts">
  import { afterNavigate } from '$app/navigation';
  import { getAppearance, setAppearance, type Appearance } from '../appearance';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Keys from './Keys.svelte';

  const person = $derived(session.current?.user);
  const looks: Appearance[] = ['system', 'light', 'dark'];
  let appearance = $state(getAppearance());
  let problem = $state('');
  let menu = $state<HTMLElement>();
  let keys = $state(false);

  // Following a link changes the page around the menu, and does not close it by itself.
  afterNavigate(() => menu?.hidePopover());

  async function leave() {
    problem = '';
    await session.signOut().catch(() => (problem = t.account.signOutProblem));
  }

  function asked(event: KeyboardEvent) {
    if (event.key === '?' && !(event.target instanceof Element && event.target.closest('input, textarea, select'))) keys = true;
  }

  function choose(look: Appearance) {
    appearance = look;
    setAppearance(look);
  }
</script>

<svelte:window onkeydown={asked} />

{#if person}
  <button class="face" type="button" popovertarget="account-menu" aria-label={t.account.menu}>
    <span>{person.display_name.trim().charAt(0).toUpperCase()}</span>
  </button>
  <div id="account-menu" popover bind:this={menu}>
    <p><strong>{person.display_name}</strong>{#if person.username}<span>{person.username}</span>{/if}</p>
    <a href="/settings/account">{t.settings.account}</a>
    <a href="/settings">{t.account.settings}</a>
    {#if session.config?.people}<a class="moved" href="/folders">{t.pages.folders}</a>{/if}
    <a class="moved" href="/trash">{t.pages.trash}</a>
    <button class="keys" type="button" onclick={() => { menu?.hidePopover(); keys = true; }}>{t.keys.title}</button>
    <button type="button" onclick={leave}>{t.account.signOut}</button>
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    <fieldset>
      <legend>{t.account.appearance}</legend>
      <div class="looks">
        {#each looks as look (look)}
          <button type="button" aria-pressed={appearance === look} onclick={() => choose(look)}>{t.account[look]}</button>
        {/each}
      </div>
    </fieldset>
  </div>
{/if}
{#if keys}<Keys onclose={() => (keys = false)} />{/if}

<style>
  .face {
    display: grid;
    flex: none;
    width: 44px;
    height: 44px;
    place-items: center;
    border-radius: 50%;
  }

  .face span {
    display: grid;
    width: 38px;
    height: 38px;
    place-items: center;
    border-radius: 50%;
    color: var(--ground);
    background: var(--ink);
    font-weight: 600;
  }

  [popover] {
    position: fixed;
    inset: calc(var(--bar) - 4px) 16px auto auto;
    width: 268px;
    margin: 0;
    padding: 8px;
    border: 1px solid var(--line);
    border-radius: 10px;
    color: var(--ink);
    background: var(--ground);
    box-shadow: var(--shade);
  }

  p {
    padding: 8px 12px 12px;
  }

  p span {
    display: block;
    color: var(--quiet);
  }

  a,
  [popover] > button {
    display: flex;
    align-items: center;
    width: 100%;
    min-height: 44px;
    padding: 0 12px;
    border-radius: 8px;
    text-decoration: none;
  }

  /* Where there is room, these are in the navigation. */
  @media (min-width: 701px) {
    .moved {
      display: none;
    }
  }

  /* Phones have no keys. */
  @media (hover: none) {
    [popover] > .keys {
      display: none;
    }
  }

  a:hover,
  [popover] > button:hover {
    background: var(--panel);
  }

  fieldset {
    margin-top: 8px;
    padding: 12px 8px 6px;
    border-top: 1px solid var(--line);
  }

  legend {
    float: left;
    width: 100%;
    padding: 0 4px 8px;
    color: var(--quiet);
    font-size: 15px;
    font-weight: 400;
  }

  .looks {
    display: grid;
    clear: both;
    grid-template-columns: repeat(3, 1fr);
    padding: 3px;
    border-radius: 8px;
    background: var(--panel);
  }

  .looks button {
    min-height: 44px;
    border-radius: 6px;
  }

  .looks [aria-pressed='true'] {
    background: var(--ground);
    box-shadow: 0 1px 3px #0003;
    font-weight: 600;
  }
</style>
