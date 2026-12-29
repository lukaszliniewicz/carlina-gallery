<script lang="ts">
  import Back from '#lib/frame/Back.svelte';
  import Bar from '#lib/frame/Bar.svelte';
  import Deeds from '#lib/programs/Deeds.svelte';
  import { t } from '#lib/text/index.ts';
  import Toast from '#lib/ui/Toast.svelte';
</script>

{#snippet back()}<Back href="/folders" label={t.folders.back} />{/snippet}
<Bar title={t.files.history} before={back} />
<main><Deeds files /></main>
<Toast />

<style>
  main {
    max-width: 780px;
    padding: 8px 8px 90px;
  }
</style>
