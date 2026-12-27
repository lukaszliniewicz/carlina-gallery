<!-- The gallery as a person opens it: signing in first, then the old photo pages. -->
<script lang="ts">
  import { page } from '$app/state';
  import Layout from '../routes/+layout.svelte';
  import Page from '../routes/+page.svelte';
</script>

<Layout>
  {#if page.url.pathname === '/'}<Page />{:else}<p>A settings page</p>{/if}
</Layout>
