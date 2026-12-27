<script lang="ts">
  import { page } from '$app/state';
  import FolderPage from '#lib/folders/FolderPage.svelte';
</script>

{#key page.params.id}<FolderPage id={page.params.id!} />{/key}
