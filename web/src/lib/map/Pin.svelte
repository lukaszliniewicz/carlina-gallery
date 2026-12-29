<!-- One group of photos on the map. -->
<script lang="ts">
  import { locale, t } from '../text';
  import Picture from '../ui/Picture.svelte';
  import type { Group } from './api';

  let { group, onopen }: { group: Group; onopen: (group: Group) => void } = $props();
</script>

<button type="button" aria-label={t.places.group(group.photo.place, group.photos)} onclick={() => onopen(group)}>
  <span><Picture photo={group.photo} width={52} alt="" /></span>
  {#if group.photos > 1}<b>{group.photos.toLocaleString(locale)}</b>{/if}
</button>

<style>
  button {
    position: relative;
    display: block;
    width: 56px;
    height: 56px;
    padding: 2px;
    border: 0;
    border-radius: 9px;
    background: var(--ground);
    box-shadow: 0 1px 5px #0007;
    cursor: pointer;
  }

  button:hover,
  button:focus-visible {
    background: var(--thistle);
  }

  span {
    display: block;
    height: 100%;
    overflow: hidden;
    border-radius: 7px;
    background: var(--panel);
  }

  b {
    position: absolute;
    top: -9px;
    right: -9px;
    min-width: 24px;
    padding: 1px 7px;
    border-radius: 12px;
    color: var(--on-thistle);
    background: var(--thistle);
    font-size: 14px;
    text-align: center;
  }
</style>
