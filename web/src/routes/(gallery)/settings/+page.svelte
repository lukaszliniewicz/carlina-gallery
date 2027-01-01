<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';

  // A phone shows the list of settings here. Others have it in the sidebar, and room for the first page.
  onMount(() => {
    if (matchMedia('(min-width: 701px)').matches) void goto('/settings/account', { replace: true });
  });
</script>
