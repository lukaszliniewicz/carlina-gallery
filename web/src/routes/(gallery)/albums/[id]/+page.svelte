<script lang="ts">
  import { page } from '$app/state';
  import AlbumPage from '#lib/albums/AlbumPage.svelte';
</script>

{#key page.params.id}<AlbumPage id={page.params.id!} />{/key}
