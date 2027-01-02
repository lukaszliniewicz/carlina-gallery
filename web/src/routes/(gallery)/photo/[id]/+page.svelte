<!-- A photo that was opened by its address. From a page with photos it opens above that page instead. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { onMount, untrack } from 'svelte';
  import { monthOf, type Photo } from '#lib/photos/api.ts';
  import { PhotoList } from '#lib/photos/list.svelte.ts';
  import { pageOf, questionIn } from '#lib/photos/question.ts';
  import Viewer from '#lib/viewer/Viewer.svelte';

  const search = untrack(() => page.url.search);
  const list = new PhotoList(questionIn(search));

  onMount(() => {
    void list.refresh();
    // The photo itself does not need the months, but its neighbours do.
    const again = setInterval(() => { if (!list.months) void list.refresh(); }, 5000);
    return () => {
      clearInterval(again);
      list.close();
    };
  });

  function close(photo?: Photo) {
    void goto(pageOf(search), photo && { state: { at: { month: monthOf(photo, list.question), share: 0, photo: photo.id, below: -window.innerHeight / 3 } } });
  }
</script>

<Viewer {list} id={page.params.id!} onstay={({ id }) => void goto(`/photo/${id}${search}`, { replace: true, reset: false })} onclose={close} />
