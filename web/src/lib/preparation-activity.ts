import type { Membership } from './auth';
import type { BackgroundPregenerationStatus } from './background-pregeneration';
import { libraryDerivativePreparationReadinessLabel, type LibraryDerivativePreparationStatus } from './library-derivative-preparation';
import type { SourceBinding, SourcePreparation, SourcePreparationStages } from './sources';

export type PreparationActivityRow = {
  key: string;
  title: string;
  detail: string;
  targetID: string;
  targetLabel: string;
};

export type PreparationStatusState<T> =
  | { state: 'loading' }
  | { state: 'unavailable' }
  | { state: 'ready'; status: T };

export type SourcePreparationActivityState =
  | { state: 'loading' }
  | { state: 'unavailable' }
  | { state: 'none' }
  | { state: 'ready'; preparation: SourcePreparation };

export type SourcePreparationStageState =
  | { state: 'loading' }
  | { state: 'unavailable' }
  | { state: 'refreshing'; stages: SourcePreparationStages }
  | { state: 'clean'; stages: SourcePreparationStages };

export type PreparationActivityInput = {
  memberships: Membership[];
  sources: SourceBinding[];
  sourcePreparationStates: Record<string, SourcePreparationActivityState>;
  sourcePreparationStageStates?: Record<string, SourcePreparationStageState>;
  historicalStates: Record<string, PreparationStatusState<LibraryDerivativePreparationStatus>>;
  backgroundStates: Record<string, PreparationStatusState<BackgroundPregenerationStatus>>;
  historicalEnabled: boolean;
  sourcesEnabled: boolean;
};

export function buildPreparationActivityRows(input: PreparationActivityInput): PreparationActivityRow[] {
  const rows: PreparationActivityRow[] = [];

  if (input.sourcesEnabled) {
    for (const source of input.sources) {
      rows.push(sourceActivityRow(
        source,
        input.sourcePreparationStates[source.id],
        input.sourcePreparationStageStates?.[source.id]
      ));
    }
  }

  for (const membership of input.memberships) {
    if (input.historicalEnabled) {
      rows.push(historicalActivityRow(membership, input.historicalStates[membership.library_id]));
    }
    rows.push(backgroundActivityRow(membership, input.backgroundStates[membership.library_id]));
  }

  return rows;
}

function sourceActivityRow(
  source: SourceBinding,
  activity: SourcePreparationActivityState | undefined,
  stageActivity: SourcePreparationStageState | undefined
): PreparationActivityRow {
  const title = `${source.library_name} · ${source.kind === 'local_readonly' ? 'Local source' : 'Nextcloud source'}`;
  const target = {
    key: `source:${source.id}`,
    title,
    targetID: 'source-settings',
    targetLabel: 'View sources'
  };
  const scan = source.latest_scan;
  if (!scan) return { ...target, detail: 'Discovery has not been started.' };
  if (scan.state === 'running') {
    return { ...target, detail: `Discovery is in progress; ${scan.pending_directories} folders remained at the last checkpoint.` };
  }
  if (scan.state === 'failed') return { ...target, detail: 'Discovery stopped before completing.' };
  if (scan.state === 'cancelled') return { ...target, detail: 'Discovery was cancelled before completing.' };
  if (!activity || activity.state === 'loading') {
    return { ...target, detail: 'Selected-source preparation status is loading.' };
  }
  if (activity.state === 'unavailable') {
    return { ...target, detail: 'Selected-source preparation status is unavailable. View the source details and refresh to retry.' };
  }
  if (activity.state === 'none') {
    return {
      ...target,
      detail: `Discovery is complete with ${scan.objects_seen} records observed. Selected-source preparation has not been started.`
    };
  }
  const { preparation } = activity;
  if (preparation.scan_id !== scan.id) {
    return { ...target, detail: 'Selected-source preparation status is loading for the current discovery.' };
  }
  const accounted = `${preparation.processed_count} of ${preparation.eligible_count} selected photos accounted for`;
  const discovery = `Discovery observed ${scan.objects_seen} records.`;
  const stageDetail = sourcePreparationStageDetail(stageActivity, preparation.id);
  switch (preparation.state) {
    case 'queued':
      return { ...target, detail: `${discovery} Selected-source preparation is queued; ${accounted}. This is not a gallery-readiness count. ${stageDetail}` };
    case 'running':
      return { ...target, detail: `${discovery} Selected-source preparation is running; ${accounted}. This is not a gallery-readiness count. ${stageDetail}` };
    case 'enqueued':
      return { ...target, detail: `${discovery} Selected-source preparation accounted for all selected photos. Inspection and gallery previews may still be processing. ${stageDetail}` };
    case 'cancelled':
      return { ...target, detail: `${discovery} Selected-source preparation was cancelled after ${accounted}. ${stageDetail}` };
    case 'failed':
      return { ...target, detail: `${discovery} Selected-source preparation stopped after ${accounted}. ${stageDetail}` };
  }
}

function sourcePreparationStageDetail(
  stageActivity: SourcePreparationStageState | undefined,
  preparationID: string
): string {
  if (!stageActivity || stageActivity.state === 'loading') return 'Current stage evidence is loading.';
  if (stageActivity.state === 'unavailable') {
    return 'Current stage evidence is unavailable; view the source details and refresh to retry.';
  }
  if (stageActivity.stages.preparation.id !== preparationID) {
    return 'Current stage evidence is loading for this preparation.';
  }
  if (stageActivity.state === 'refreshing') {
    return 'Current stage evidence is being recalculated; counts are withheld and do not indicate readiness.';
  }
  const { queued, cached, inspecting, catalogue_ready: catalogueReady, failed } = stageActivity.stages;
  return `Current stage evidence: ${queued} queued, ${cached} cached, ${inspecting} being inspected, ${catalogueReady} Catalogue-ready, and ${failed} failed. These evidence counts can overlap; they are not a percentage, total, or final-readiness measure. Catalogue-ready means current metadata and source visibility for ordinary browsing, not derivative readiness.`;
}

function historicalActivityRow(
  membership: Membership,
  activity?: PreparationStatusState<LibraryDerivativePreparationStatus>
): PreparationActivityRow {
  const target = {
    key: `historical:${membership.library_id}`,
    title: `${membership.library_name} · Historical photos`,
    targetID: `library-derivative-preparation-panel-${membership.library_id}`,
    targetLabel: 'View historical preparation'
  };
  if (!activity || activity.state === 'loading') return { ...target, detail: 'Historical preparation status is loading.' };
  if (activity.state === 'unavailable') {
    return { ...target, detail: 'Historical preparation status is unavailable. View the detailed panel to retry.' };
  }
  const { status } = activity;
  if (!status.run) return { ...target, detail: 'No historical preparation run has been started.' };

  const { run } = status;
  if (run.readiness) {
    const readiness = run.readiness;
    const label = libraryDerivativePreparationReadinessLabel(readiness);
    if (readiness.state === 'refreshing') return { ...target, detail: label };
    const coverage = readiness.cohort_closed ? `${readiness.total} captured photos` : `at least ${readiness.total} captured photos`;
    return {
      ...target,
      detail: `${label} Of ${coverage}, ${readiness.initial_ready} have initial previews and ${readiness.final_ready} have selected formats ready; ${readiness.pending} are waiting, ${readiness.failed} need retry, and ${readiness.stale} changed or are no longer eligible.`
    };
  }
  let scheduling: string;
  switch (run.state) {
    case 'queued':
      scheduling = 'Historical scheduling is queued.';
      break;
    case 'freezing':
      scheduling = 'The historical workset is being frozen.';
      break;
    case 'scheduling':
      scheduling = `Historical scheduling is active; ${run.progress.processed} items have been classified.`;
      break;
    case 'cancel_requested':
      scheduling = 'Historical scheduling cancellation was requested.';
      break;
    case 'completed':
      scheduling = 'Historical scheduling and classification finished.';
      break;
    case 'cancelled':
      scheduling = 'Historical scheduling was cancelled.';
      break;
    case 'dead':
      scheduling = 'Historical scheduling stopped and can be retried.';
      break;
    case 'superseded':
      scheduling = 'Historical scheduling stopped because image-preparation settings changed.';
      break;
  }

  const execution = run.execution;
  if (!execution) return { ...target, detail: `${scheduling} Rendering activity is not available for this run.` };
  if (execution.state === 'refreshing') {
    return { ...target, detail: `${scheduling} Rendering counts are being revalidated; no progress or readiness claim is available.` };
  }
  const active = execution.queued + execution.running + execution.partial;
  if (active > 0) {
    return {
      ...target,
      detail: `${scheduling} Browser-image rendering still has ${execution.queued} queued, ${execution.running} running, and ${execution.partial} partial requests; these counts do not mean photos are ready.`
    };
  }
  if (execution.failed > 0 || execution.superseded > 0) {
    return {
      ...target,
      detail: `${scheduling} Rendering has no active requests, with ${execution.failed} failed and ${execution.superseded} superseded; photo readiness is checked when viewed.`
    };
  }
  return {
    ...target,
    detail: `${scheduling} The scheduled rendering requests are complete; photo readiness is checked separately when viewed.`
  };
}

function backgroundActivityRow(
  membership: Membership,
  activity?: PreparationStatusState<BackgroundPregenerationStatus>
): PreparationActivityRow {
  const target = {
    key: `background:${membership.library_id}`,
    title: `${membership.library_name} · New photos`,
    targetID: `background-pregeneration-panel-${membership.library_id}`,
    targetLabel: 'View background preparation'
  };
  if (!activity || activity.state === 'loading') return { ...target, detail: 'New-photo background configuration is loading.' };
  if (activity.state === 'unavailable') {
    return { ...target, detail: 'New-photo background configuration is unavailable. View the detailed panel to retry.' };
  }
  const { status } = activity;
  switch (status.mode) {
    case 'off':
      return { ...target, detail: 'Background preparation is configured Off. Visible previews still work on demand.' };
    case 'policy_refinement':
      return {
        ...target,
        detail: `Follow and refine is configured for up to ${status.recent_limit} recent photos, with initial previews before preferred versions and up to ${status.lightbox_recent_limit} larger previews. This is configuration, not a claim that photos are ready.`
      };
    case 'policy':
      return {
        ...target,
        detail: `Background preparation is configured to follow the image policy for recent previews, including up to ${status.lightbox_recent_limit} larger previews. Other fallback formats stay on demand. This is configuration, not a claim that work is active or complete.`
      };
    case 'selected':
      return {
        ...target,
        detail: `Background preparation is configured for selected recent preview recipes and formats${status.recipes.includes('lightbox') ? `, including up to ${status.lightbox_recent_limit} recent lightbox previews` : ''}. This is configuration, not a claim that work is active or complete.`
      };
    case 'all':
      return {
        ...target,
        detail: `Background preparation is configured for all policy-authorized recent previews, including up to ${status.lightbox_recent_limit} recent lightbox previews. This is configuration, not a claim that work is active or complete.`
      };
  }
}
