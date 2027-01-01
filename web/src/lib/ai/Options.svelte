<!-- How to talk to a model that describes photos. Most people never need this. -->
<script lang="ts">
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';

  let { atOnce = $bindable(), wait = $bindable(), tokens = $bindable(), extra = $bindable() }: {
    atOnce: number;
    wait: number;
    tokens: number;
    extra: string;
  } = $props();

  const id = $props.id();
</script>

<details>
  <summary><Icon name="right" />{t.ai.more}</summary>
  <div>
    <div class="field">
      <label for="{id}-at-once">{t.ai.atOnce}</label>
      <input id="{id}-at-once" type="number" bind:value={atOnce} min="1" max="16" required aria-describedby="{id}-at-once-help" />
      <small id="{id}-at-once-help">{t.ai.atOnceHelp}</small>
    </div>
    <div class="field">
      <label for="{id}-wait">{t.ai.wait}</label>
      <input id="{id}-wait" type="number" bind:value={wait} min="1" max="3600" required aria-describedby="{id}-wait-help" />
      <small id="{id}-wait-help">{t.ai.waitHelp}</small>
    </div>
    <div class="field">
      <label for="{id}-tokens">{t.ai.tokens}</label>
      <input id="{id}-tokens" type="number" bind:value={tokens} min="256" max="65536" required aria-describedby="{id}-tokens-help" />
      <small id="{id}-tokens-help">{t.ai.tokensHelp}</small>
    </div>
    <div class="field">
      <label for="{id}-extra">{t.ai.extra}</label>
      <textarea id="{id}-extra" rows="3" bind:value={extra} spellcheck="false" autocomplete="off" aria-describedby="{id}-extra-help"></textarea>
      <small id="{id}-extra-help">{t.ai.extraHelp} <code>{'{"chat_template_kwargs": {"enable_thinking": false}}'}</code></small>
    </div>
  </div>
</details>

<style>
  details > div {
    display: grid;
    padding-top: 10px;
    gap: 20px;
  }

  textarea,
  code {
    font: 15px/1.5 ui-monospace, monospace;
  }

  code {
    overflow-wrap: anywhere;
  }
</style>
