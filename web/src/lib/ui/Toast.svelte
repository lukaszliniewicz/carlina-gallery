<!-- Shows the message of the page. A dialog that covers the page has to have one of its own, because nothing behind it can be used. -->
<script lang="ts">
  import { t } from '../text';
  import Icon from './Icon.svelte';
  import { message, type Action } from './message.svelte';

  let { above = false }: { above?: boolean } = $props();

  /** Not while the pointer or the keyboard is still there. */
  function wait({ currentTarget, relatedTarget }: MouseEvent | FocusEvent) {
    const said = currentTarget as HTMLElement;
    if (!said.matches(':hover') && !said.contains(document.activeElement) && !said.contains(relatedTarget as Node | null)) message.wait();
  }

  function run(action: Action) {
    message.close();
    action.run();
  }
</script>

{#if message.share !== undefined}
  <div class={['message', { above }]}><div class="said working"><span>{message.text}<progress value={message.share} aria-label={message.text}></progress></span></div></div>
{/if}
<div class={['message', { above }]} role="status">
  <!-- Said once. Every step of it would be too much to listen to. -->
  {#if message.share !== undefined}<span class="sr-only">{t.common.saving}</span>{/if}
  {#if message.text && message.share === undefined}
    <!-- svelte-ignore a11y_no_static_element_interactions (only waits longer) -->
    <div class="said" onpointerenter={() => message.hold()} onpointerleave={wait} onfocusin={() => message.hold()} onfocusout={wait}>
      <span>{message.text}</span>
      {#each message.actions as action (action.label)}<button type="button" onclick={() => run(action)}>{action.label}</button>{/each}
      <button class="close" type="button" aria-label={t.common.close} onclick={() => message.close()}><Icon name="close" /></button>
    </div>
  {/if}
</div>

<style>
  .message {
    position: fixed;
    bottom: 28px;
    left: 50%;
    z-index: 30;
    translate: -50% 0;
  }

  .above {
    inset: 12px auto auto 50%;
  }

  .said {
    display: flex;
    align-items: center;
    width: max-content;
    max-width: min(640px, calc(100vw - 24px));
    min-height: 52px;
    padding: 4px 4px 4px 18px;
    gap: 4px;
    border-radius: 10px;
    color: var(--ground);
    background: var(--ink);
    box-shadow: 0 10px 30px #0006;
  }

  .working {
    padding-right: 18px;
  }

  span {
    flex: 1;
    padding: 6px 0;
    line-height: 1.35;
  }

  progress {
    display: block;
    width: 260px;
    max-width: 100%;
    height: 6px;
    margin: 8px 0 4px;
    accent-color: var(--thistle);
  }

  button {
    min-width: 44px;
    min-height: 44px;
    padding: 0 12px;
    border-radius: 8px;
    font-weight: 600;
    text-decoration: underline;
    text-underline-offset: 3px;
  }

  button:focus-visible {
    outline-color: currentColor;
    outline-offset: -3px;
  }

  .close {
    display: grid;
    padding: 0;
    place-items: center;
  }

  @media (max-width: 700px) {
    .message:not(.above) {
      bottom: calc(76px + env(safe-area-inset-bottom));
    }
  }
</style>
