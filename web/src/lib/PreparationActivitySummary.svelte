<script lang="ts">
  import type { Membership } from './auth';
  import type { BackgroundPregenerationStatus } from './background-pregeneration';
  import type { LibraryDerivativePreparationStatus } from './library-derivative-preparation';
  import {
    buildPreparationActivityRows,
    type PreparationStatusState,
    type SourcePreparationActivityState,
    type SourcePreparationStageState
  } from './preparation-activity';
  import type { SourceBinding } from './sources';

  let {
    memberships,
    sources,
    sourcePreparationStates,
    sourcePreparationStageStates,
    historicalStates,
    backgroundStates,
    historicalEnabled,
    sourcesEnabled
  }: {
    memberships: Membership[];
    sources: SourceBinding[];
    sourcePreparationStates: Record<string, SourcePreparationActivityState>;
    sourcePreparationStageStates: Record<string, SourcePreparationStageState>;
    historicalStates: Record<string, PreparationStatusState<LibraryDerivativePreparationStatus>>;
    backgroundStates: Record<string, PreparationStatusState<BackgroundPregenerationStatus>>;
    historicalEnabled: boolean;
    sourcesEnabled: boolean;
  } = $props();

  const rows = $derived(buildPreparationActivityRows({
    memberships,
    sources,
    sourcePreparationStates,
    sourcePreparationStageStates,
    historicalStates,
    backgroundStates,
    historicalEnabled,
    sourcesEnabled
  }));

  function focusTarget(event: MouseEvent, targetID: string) {
    const target = document.getElementById(targetID);
    if (!target) return;
    event.preventDefault();
    target.focus({ preventScroll: true });
    target.scrollIntoView({ behavior: 'smooth', block: 'start' });
  }
</script>

<article class="settings-card preparation-activity-card" aria-labelledby="preparation-activity-title">
  <h2 id="preparation-activity-title">Preparation activity</h2>
  <p class="settings-note">Source intake, captured photo readiness, scheduling and recent-photo settings are reported separately. Scheduled work becomes ready only after its previews are published.</p>
  {#if rows.length === 0}
    <p class="settings-note">No preparation activity is available for the libraries you manage.</p>
  {:else}
    <ul class="preparation-activity-list">
      {#each rows as row (row.key)}
        <li>
          <div>
            <strong>{row.title}</strong>
            <span>{row.detail}</span>
          </div>
          <a class="quiet-action" href={`#${row.targetID}`} onclick={(event) => focusTarget(event, row.targetID)}>{row.targetLabel}</a>
        </li>
      {/each}
    </ul>
  {/if}
</article>

<style>
  .preparation-activity-card {
    display: grid;
    gap: 0.8rem;
  }

  .preparation-activity-card h2,
  .preparation-activity-card p {
    margin: 0;
  }

  .preparation-activity-list {
    display: grid;
    gap: 0.65rem;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .preparation-activity-list li {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 1rem;
    padding-top: 0.65rem;
    border-top: 1px solid var(--line);
  }

  .preparation-activity-list li > div {
    display: grid;
    gap: 0.25rem;
    min-width: 0;
  }

  .preparation-activity-list span {
    color: var(--muted);
    line-height: 1.45;
  }

  .preparation-activity-list a {
    display: inline-flex;
    align-items: center;
    min-height: 44px;
    flex: none;
    text-decoration: none;
  }

  @media (max-width: 720px) {
    .preparation-activity-list li {
      align-items: start;
      flex-direction: column;
    }
  }
</style>
