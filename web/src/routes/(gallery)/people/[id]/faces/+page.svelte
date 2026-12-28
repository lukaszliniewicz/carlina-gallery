<script lang="ts">
  import { page } from '$app/state';
  import Check from '#lib/people/Check.svelte';
</script>

{#key page.params.id}<Check id={page.params.id!} />{/key}
