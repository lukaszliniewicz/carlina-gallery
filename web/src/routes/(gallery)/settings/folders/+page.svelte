<script lang="ts">
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { session } from '#lib/session.svelte.ts';
  import PhotoFolders from '#lib/PhotoFolders.svelte';
</script>

{#if session.current && session.config}
  <div class="settings-view">
    <PhotoFolders auth={session.current} nextcloudEnabled={session.config.nextcloud_linking_enabled}
      onfirst={page.url.searchParams.has('first') ? () => void goto('/') : undefined} />
  </div>
{/if}
