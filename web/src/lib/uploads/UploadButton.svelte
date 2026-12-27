<!-- Belongs into the bar of a page. -->
<script lang="ts">
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import type { Destination } from './api';
  import { uploads } from './uploads.svelte';

  let { destination }: { destination?: Destination } = $props();

  $effect(() => {
    uploads.here = destination;
    return () => (uploads.here = undefined);
  });

  const may = $derived(session.config?.browser_upload_enabled && session.current?.memberships.some(({ library_id, role }) =>
    role !== 'viewer' && (!destination || destination.library === library_id)));
</script>

{#if may}
  <button class="quiet-action" type="button" title={t.uploads.title} onclick={() => (uploads.asking = { files: [], destination })}>
    <Icon name="upload" /><span>{t.uploads.button}</span>
  </button>
{/if}

<style>
  @media (max-width: 1120px) {
    span {
      position: absolute;
      width: 1px;
      height: 1px;
      overflow: hidden;
      clip-path: inset(50%);
    }
  }
</style>
