<!-- The name of a folder or of a file. A slash would lead into another folder. -->
<script lang="ts">
  import { t } from '../text';

  let { name = $bindable(), label, ending, problem }: {
    name: string;
    label: string;
    /** Of a file. It stays as it is. */
    ending?: string;
    problem?: string;
  } = $props();

  const id = $props.id();
  let field = $state<HTMLInputElement>();

  $effect(() => field?.select());
  $effect(() => field?.setCustomValidity(name.includes('/') ? t.files.noSlash : ''));
</script>

<div class="field">
  <label for={id}>{label}</label>
  <div>
    <input
      {id} bind:this={field} bind:value={name} required maxlength="200" autocomplete="off" autocapitalize="off" spellcheck="false"
      aria-describedby={ending ? `${id}-ending` : undefined}
    />
    {#if ending}<span id="{id}-ending">{ending}</span>{/if}
  </div>
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
</div>

<style>
  .field > div {
    display: flex;
    align-items: center;
    width: 100%;
    gap: 8px;
  }

  input {
    flex: 1;
    min-width: 0;
  }

  span {
    color: var(--quiet);
  }
</style>
