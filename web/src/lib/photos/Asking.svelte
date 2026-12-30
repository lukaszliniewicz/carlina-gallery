<!-- What a change needs to know first, in a dialog of its own. -->
<script lang="ts" module>
  export type Question = 'album' | 'tags' | 'date' | 'place' | 'folder' | 'name' | 'person';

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
  import PersonDialog from './PersonDialog.svelte';
  import PlaceDialog from './PlaceDialog.svelte';
  import TagDialog from './TagDialog.svelte';

  let { question, onclose, onchanged, ...asked }: Asked & { question: Question; /** Also after somebody has closed the dialog */ onchanged?: () => void } = $props();

  const dialogs = { album: AlbumDialog, tags: TagDialog, date: DateDialog, place: PlaceDialog, folder: MoveDialog, name: NameDialog, person: PersonDialog };
  const Dialog = $derived(dialogs[question]);

  // A change goes on when somebody closes its dialog. What it says at the end is not about the next dialog.
  let open = true;
  $effect(() => () => void (open = false));

  function close(done: boolean) {
    if (done) onchanged?.();
    if (open) onclose(done);
  }
</script>

<Dialog {...asked} onclose={close} />
