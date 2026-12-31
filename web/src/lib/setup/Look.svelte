<!-- How the photos look, before most of the previews are made. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import type { AuthenticatedSession } from '../auth';
  import { same, type Choice } from '../preview-choice/api';
  import Choices from '../preview-choice/Choices.svelte';
  import { Previews } from '../preview-choice/choosing.svelte';
  import { t } from '../text';

  let { auth, next }: { auth: AuthenticatedSession; next: string } = $props();

  /** So many previews are quickly made again. For more, there is a button in the settings. */
  const few = 5000;

  const previews = new Previews();
  /** What the gallery was last asked to save. It can have done so although its answer got lost. */
  let asked: Choice | undefined;
  let left = false;
  onMount(() => {
    const stop = previews.follow();
    return () => {
      left = true;
      stop();
    };
  });

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (previews.changed) {
      asked = { ...previews.choice };
      if (!(await previews.save(auth.csrf_token))) return;
    }
    // The first photos have come in already, and all of them should look the same.
    const before = previews.status?.others ?? 0;
    const chosen = asked && previews.now && same(asked, previews.now);
    if (chosen && before && before <= few && !(await previews.remake(auth.csrf_token))) return;
    if (!left) await goto(next);
  }
</script>

<form class="settings-form" onsubmit={save}>
  <fieldset disabled={!previews.status || previews.busy}>
    <Choices {auth} {previews} />
    <div class="actions"><button class="primary-action" type="submit">{t.setup.next}</button></div>
  </fieldset>
  {#if previews.problem}<p class="form-message error" role="alert">{previews.problem}</p>{/if}
</form>
