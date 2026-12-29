<script lang="ts">
  import { session } from '#lib/session.svelte.ts';
  import FaceSettings from '#lib/people/FaceSettings.svelte';
</script>

{#if session.current}<FaceSettings auth={session.current} />{/if}
