<script lang="ts">
  import { page } from '$app/state';
  import PersonPage from '#lib/people/PersonPage.svelte';
</script>

{#key page.params.id}<PersonPage id={page.params.id!} />{/key}
