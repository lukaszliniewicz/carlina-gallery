<!--
  The original in pieces, laid over the preview of an enlarged photo. The server cuts them when somebody looks that closely
  for the first time.
-->
<script lang="ts">
  import type { Photo } from '../photos/api';
  import { tiles, type Box, type Room } from '../photos/zoom';
  import { ask } from '../request';
  import { t } from '../text';

  let { photo, box, room }: { photo: Photo; box: Box; room: Room } = $props();

  type Answer = { state: string; tiles_total: number; tiles_ready: number; revision_id: string };

  let answer = $state.raw<Answer>();
  let failed = $state(false);
  const { id, version } = $derived(photo);
  // The file may have been replaced since the page has heard of the photo, or since the pieces were cut.
  const ready = $derived(answer?.state === 'ready' && answer.revision_id === version);
  const pieces = $derived(ready ? tiles(photo, box, room, window.devicePixelRatio) : []);

  $effect(() => {
    const path = `/api/v1/gallery/assets/${encodeURIComponent(id)}/deep-zoom`;
    const wanted = version;
    failed = false;
    const under = new AbortController();
    const { signal } = under;
    let again: ReturnType<typeof setTimeout>;
    async function look(first: boolean) {
      try {
        answer = await (first
          ? ask<Answer>(`${path}/prepare`, { method: 'POST', body: {}, signal })
          : ask<Answer>(`${path}/info.json`, { signal }));
        if (answer.state === 'queued' || answer.state === 'processing') again = setTimeout(() => void look(false), 700);
        else failed = answer.state !== 'ready' || answer.revision_id !== wanted;
      } catch {
        failed = !signal.aborted;
      }
    }
    void look(true);
    return () => {
      under.abort();
      clearTimeout(again);
    };
  });
</script>

{#each pieces as piece (piece.address)}
  <img
    src={piece.address} alt="" decoding="async" draggable="false" onerror={(event) => (event.currentTarget as HTMLElement).remove()}
    style:left="{piece.left * 100}%" style:top="{piece.top * 100}%" style:width="{piece.width * 100}%" style:height="{piece.height * 100}%"
  />
{/each}
{#if !ready}
  <p role="status">{failed ? t.photo.notSharper : t.photo.sharper(answer?.tiles_total ? Math.floor((answer.tiles_ready / answer.tiles_total) * 100) : 0)}</p>
{/if}

<style>
  img {
    position: absolute;
  }

  /* The slide is moved by a transformation, so this is fixed to the slide. */
  p {
    position: fixed;
    bottom: 16px;
    left: 50%;
    z-index: 1;
    padding: 6px 14px;
    border-radius: 8px;
    background: #0d0d0ecc;
    font-size: 15px;
    translate: -50% 0;
  }
</style>
