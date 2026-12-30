<!-- Which photos of a library a provider outside the gallery may have. Only what this person decides about can be ticked. -->
<script lang="ts">
  import { t } from '../text';
  import { sourceNames, type Approval } from './approvals';

  let { title, help, approvals, busy, onsave }: {
    title: string;
    help: string;
    approvals: Approval[];
    /** This form or another one beside it is being saved, and each answer is about all of them. */
    busy: boolean;
    /** Says whether it was saved and `approvals` has it by now. */
    onsave: (allowed: { uploaded: boolean; source_ids: string[] }) => Promise<boolean>;
  } = $props();

  let names = $state.raw<Record<string, string>>({});
  /** What somebody has ticked and not saved yet. A folder in it can be gone by now. */
  let chosen = $state.raw<string[]>();

  const ticked = $derived(
    approvals.filter((one) => one.yours && (chosen ? chosen.includes(one.source_id) : one.allowed || one.outdated)).map((one) => one.source_id)
  );
  /** Whether saving would change something, or confirm or take back what is out of date */
  const unsaved = $derived(approvals.some((one) => one.yours && (one.outdated || one.allowed !== ticked.includes(one.source_id))));

  $effect(() => {
    // The rest of the form works without the names.
    sourceNames().then((found) => (names = found), () => {});
  });

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (await onsave({ uploaded: ticked.includes(''), source_ids: ticked.filter((id) => id !== '') })) chosen = undefined;
  }
</script>

<form onsubmit={save}>
  <fieldset disabled={busy}>
    <legend>{title}</legend>
    <p>{help}</p>
    {#each approvals as { source_id, allowed, outdated, yours } (source_id)}
      <label class="choice">
        <input
          type="checkbox" disabled={!yours} checked={yours ? ticked.includes(source_id) : allowed}
          onchange={(event) => { chosen = event.currentTarget.checked ? [...ticked, source_id] : ticked.filter((id) => id !== source_id); }}
        />
        <span>
          <strong>{source_id ? (names[source_id] ?? t.approvals.otherFolder) : t.approvals.uploaded}</strong>
          {#if !yours}<small>{source_id ? t.approvals.ownerDecides : t.approvals.managerDecides}</small>
          {:else if outdated}<small>{t.approvals.outdated}</small>{/if}
        </span>
      </label>
    {/each}
    <div class="actions"><button class="primary-action" type="submit" disabled={!unsaved}>{t.common.save}</button></div>
  </fieldset>
</form>
