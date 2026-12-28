<!-- The cut-out of a face. It fills what is around it. -->
<script lang="ts">
  import Icon from '../ui/Icon.svelte';
  import type { Face } from './api';

  let { face, alt = '' }: { face?: Face; alt?: string } = $props();

  let broken = $state<string>();
</script>

{#if face && broken !== face.picture}
  <img src={face.picture} {alt} loading="lazy" decoding="async" draggable="false" onerror={() => (broken = face.picture)} />
{:else}
  <span role={alt ? 'img' : undefined} aria-label={alt || undefined}><Icon name="person" /></span>
{/if}

<style>
  img,
  span {
    display: grid;
    width: 100%;
    height: 100%;
    background: var(--panel);
  }

  img {
    color: transparent;
    object-fit: cover;
  }

  span {
    color: var(--quiet);
    place-items: center;
  }
</style>
