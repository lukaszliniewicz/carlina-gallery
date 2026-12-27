<!-- The gallery as a person opens it: signing in first, then the photos. -->
<script lang="ts">
  import { page } from '$app/state';
  import Gallery from '../routes/(gallery)/+layout.svelte';
  import Photos from '../routes/(gallery)/+page.svelte';
  import Layout from '../routes/+layout.svelte';
</script>

<Layout>
  <Gallery>{#if page.url.pathname === '/'}<Photos />{:else}<p>A settings page</p>{/if}</Gallery>
</Layout>
