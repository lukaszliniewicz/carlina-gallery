<!-- What a change needs to know first, in a dialog of its own. -->
<script lang="ts" module>
  export type Question = 'album' | 'tags' | 'date' | 'place' | 'folder' | 'name';

  /** The same for each of these dialogs */
  export type Asked = {
    list: PhotoList;
    target: Target;
    count: number;
    /** Those of the photos that are loaded. */
    photos: Photo[];
    /** Whether the photos have been changed. */
    onclose: (done: boolean) => void;
  };
</script>

<script lang="ts">
  import type { Target } from './actions';
  import AlbumDialog from './AlbumDialog.svelte';
  import type { Photo } from './api';
  import DateDialog from './DateDialog.svelte';
  import type { PhotoList } from './list.svelte';
  import MoveDialog from './MoveDialog.svelte';
  import NameDialog from './NameDialog.svelte';
  import PlaceDialog from './PlaceDialog.svelte';
  import TagDialog from './TagDialog.svelte';

  let { question, ...asked }: Asked & { question: Question } = $props();

  const dialogs = { album: AlbumDialog, tags: TagDialog, date: DateDialog, place: PlaceDialog, folder: MoveDialog, name: NameDialog };
  const Dialog = $derived(dialogs[question]);
</script>

<Dialog {...asked} />
