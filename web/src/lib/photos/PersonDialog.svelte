<!-- Says that somebody is in photos where no face can be seen. -->
<script lang="ts">
  import { addTo } from '../people/api';
  import WhoIs from '../people/WhoIs.svelte';
  import { t } from '../text';
  import type { Asked } from './Asking.svelte';

  let { target, count, photos, onclose }: Asked = $props();

  function ids() {
    const which = target.which();
    return 'photos' in which ? which.photos : [];
  }
</script>

<WhoIs
  title={t.people.whoIsIn(count)} help={t.people.addHelp} library={photos[0]?.library}
  onsaved={() => onclose(true)} onclose={(done) => void (done || onclose(false))}
  save={(who) => addTo(ids(), who)} said={(name) => t.people.added(name, t.photos.count(count))}
/>
