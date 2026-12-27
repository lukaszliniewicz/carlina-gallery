<script lang="ts">
  import { page } from '$app/state';
  import Results from '#lib/descriptions/Results.svelte';
</script>

{#key page.params.id}<Results id={page.params.id!} />{/key}
