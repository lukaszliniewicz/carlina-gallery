<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import MyAccount from '#lib/settings/MyAccount.svelte';
</script>

{#if session.current && session.config}<MyAccount auth={session.current} config={session.config} />{/if}
