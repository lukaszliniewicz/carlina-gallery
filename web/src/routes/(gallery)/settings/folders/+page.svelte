<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import PhotoFolders from '#lib/PhotoFolders.svelte';
</script>

{#if session.current && session.config}
  <PhotoFolders auth={session.current} nextcloudEnabled={session.config.nextcloud_linking_enabled} />
{/if}
