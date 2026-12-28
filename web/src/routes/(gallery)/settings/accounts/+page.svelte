<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import Accounts from '#lib/settings/Accounts.svelte';
</script>

{#if session.current}<Accounts auth={session.current} />{/if}
