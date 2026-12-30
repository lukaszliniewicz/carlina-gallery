<!-- The address that hears of every file that the gallery changes in folders on this server. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { ask } from '../request';
  import { settingsProblem } from '../settings-api';
  import { momentOf } from '../source-status';
  import { t } from '../text';

  type Hook = { address: string; worked_at?: string; problem?: string };
  const at = '/api/v1/admin/settings/change-hook';

  let hook = $state<Hook>();
  let address = $state('');
  let secret = $state('');
  /** The secret in the field if it is saved with the address and nobody has touched it since. */
  let saved = $state('');
  let saving = $state(false);
  /** The answer is from just now. */
  let fresh = $state(false);
  let problem = $state('');

  /** A secret belongs to one address, so another one never gets it by accident. */
  const needsSecret = $derived(!hook?.address || address.trim() !== hook.address);
  const offered = $derived(needsSecret && secret === saved ? '' : secret);

  onMount(() => {
    ask<Hook>(at).then((found) => { hook = found; address = found.address; }, () => { problem = t.webhook.loadProblem; });
  });

  function enter(value: string) {
    secret = value;
    saved = '';
  }

  function make() {
    enter(Array.from(crypto.getRandomValues(new Uint8Array(24)), (byte) => byte.toString(16).padStart(2, '0')).join(''));
  }

  async function save(wanted: string) {
    if (saving) return;
    saving = true;
    fresh = false;
    problem = '';
    try {
      hook = await ask<Hook>(at, { method: 'PUT', body: { address: wanted, ...(wanted && offered ? { secret: offered } : {}) } });
      address = hook.address;
      // The secret stays until the page is left, because somebody still has to enter it in the other program.
      secret = saved = wanted ? offered : '';
      fresh = true;
    } catch (error) {
      problem = settingsProblem(error, t.webhook.refused, t.webhook.problem);
    } finally {
      saving = false;
    }
  }
</script>

<div class="settings-view">
  <form class="settings-card settings-form" onsubmit={(event) => { event.preventDefault(); void save(address.trim()); }} oninput={() => (fresh = false)}>
    <p>{t.webhook.help}</p>
    <fieldset disabled={!hook || saving}>
      <div class="field">
        <label for="hook-address">{t.webhook.address}</label>
        <input id="hook-address" type="text" inputmode="url" bind:value={address} required maxlength="480" autocomplete="off" spellcheck="false" aria-describedby="hook-address-help" />
        <small id="hook-address-help">{t.webhook.addressHelp}</small>
      </div>
      <div class="field">
        <label for="hook-secret">{t.webhook.secret}</label>
        <!-- The server says how long it may be. The browser would count some characters twice. -->
        <input id="hook-secret" type="text" bind:value={() => offered, enter} required={needsSecret} autocomplete="off" spellcheck="false" aria-describedby="hook-secret-help" />
        <small id="hook-secret-help">{t.webhook.secretHelp} {needsSecret ? '' : t.webhook.keeps}</small>
        <button class="text-action" type="button" onclick={make}>{t.webhook.make}</button>
      </div>
      <div class="actions">
        <button class="primary-action" type="submit">{saving ? t.webhook.trying : t.common.save}</button>
        {#if hook?.address}<button class="quiet-action" type="button" onclick={() => save('')}>{t.webhook.stop}</button>{/if}
      </div>
    </fieldset>
    {#if problem}<p class="form-message error" role="alert">{problem}</p>
    {:else if hook?.address && hook.problem}<p class="form-message error" role="status">{t.webhook.problems[hook.problem] ?? t.webhook.other} {t.webhook.again}</p>
    {:else if fresh}<p class="form-message success" role="status">{hook?.address ? t.webhook.works : t.webhook.stopped}</p>
    {:else if hook?.address && hook.worked_at}<p>{t.webhook.worked(momentOf(hook.worked_at))}</p>{/if}
  </form>
</div>

<style>
  .field .text-action {
    justify-self: start;
  }
</style>
