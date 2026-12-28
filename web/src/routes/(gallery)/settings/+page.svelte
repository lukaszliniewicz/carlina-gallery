<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';

  // Small screens show the list of settings here. Beside it, wide ones have room for the first page.
  onMount(() => {
    if (matchMedia('(min-width: 901px)').matches) void goto('/settings/account', { replace: true });
  });
</script>
