<!-- An address that leads nowhere, or a fault in the gallery itself. -->
<script lang="ts">
  import { page } from '$app/state';
  import { t } from '#lib/text/index.ts';
  import Welcome from '#lib/welcome/Welcome.svelte';

  const missing = $derived(page.status === 404);
</script>

<Welcome title={missing ? t.common.nowhere : t.common.fault}>
  <p>{missing ? t.common.nowhereHelp : t.common.faultHelp}</p>
  <div class="actions">
    {#if !missing}<button class="primary-action" type="button" onclick={() => location.reload()}>{t.common.loadAgain}</button>{/if}
    <!-- Loads everything anew, because nobody knows what still works. -->
    <a class="secondary-action" href="/" data-sveltekit-reload>{t.common.toPhotos}</a>
  </div>
</Welcome>
