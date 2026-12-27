<script lang="ts" module>
  // One observer for all pictures: a photo is asked for shortly before it scrolls into view.
  const arrivals = new WeakMap<Element, () => void>();
  let observer: IntersectionObserver | undefined;

  function whenNear(node: Element, arrive: () => void): () => void {
    observer ??= new IntersectionObserver(
      (entries) => {
        for (const entry of entries) if (entry.isIntersecting) arrivals.get(entry.target)?.();
      },
      { rootMargin: '50% 0px' }
    );
    arrivals.set(node, arrive);
    observer.observe(node);
    return () => observer?.unobserve(node);
  }
</script>

<script lang="ts">
  import { pictureChoices, previewStore, previewURL, type PreviewedPhoto, type PreviewNeed } from './previews.svelte';

  let {
    photo,
    alt = '',
    need = 'card',
    sizes = 'auto, 33vw',
    fit = 'cover'
  }: {
    photo: PreviewedPhoto;
    alt?: string;
    need?: PreviewNeed;
    /** How wide the picture is on the page, for the browser's choice of a file. */
    sizes?: string;
    fit?: 'cover' | 'contain';
  } = $props();

  const previews = $derived(previewStore.of(photo));
  const choices = $derived(pictureChoices(previews, need));
  // The viewer takes one file. With a choice of files the browser reports the width on the page as the picture's own,
  // and zooming needs the real one.
  const chosen = $derived(need === 'card' ? choices[0] : choices.at(-1));
  const several = $derived(need === 'card' && choices.length > 1);
  const waits = $derived(!previews.failed && (need === 'card' ? choices.length === 0 : !previews.large));

  function askWhenNear(node: HTMLElement) {
    if (!waits) return;
    const { asset_id, revision_id } = photo;
    let done: (() => void) | undefined;
    const leave = whenNear(node, () => {
      done ??= previewStore.want({ asset_id, revision_id, previews: {} }, need);
    });
    return () => {
      leave();
      done?.();
    };
  }

  function failed(event: Event) {
    const image = event.currentTarget as HTMLImageElement;
    const address = image.currentSrc || image.src;
    const broken = choices.find((choice) => address.endsWith(previewURL(choice)));
    if (broken) previewStore.broken(photo, broken);
  }
</script>

<span class="photo-picture" {@attach askWhenNear}>
  {#if chosen}
    <!-- The order matters: only a picture that already loads lazily picks its file by its real width. -->
    <img
      loading={need === 'card' ? 'lazy' : 'eager'}
      sizes={several ? sizes : undefined}
      srcset={several ? choices.map((choice) => `${previewURL(choice)} ${choice.width}w`).join(', ') : undefined}
      src={previewURL(chosen)}
      {alt}
      decoding="async"
      draggable="false"
      style:object-fit={fit}
      onerror={failed}
    />
  {:else if previews.failed}
    <span class="picture-note">This file cannot be shown</span>
  {:else}
    <span class="picture-note waiting"><span class:sr-only={need === 'card'}>The picture is being made</span></span>
  {/if}
</span>
