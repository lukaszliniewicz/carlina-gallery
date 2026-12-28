import type { SourceBinding, SourcePreparation, SourcePreparationStages } from './sources';

type PreparationActivityRow = {
  key: string;
  title: string;
  detail: string;
  targetID: string;
  targetLabel: string;
};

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

export function sourceActivityRow(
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
  return `Current stage evidence: ${queued} queued, ${cached} cached, ${inspecting} being inspected, ${catalogueReady} Catalogue-ready, and ${failed} failed. These evidence counts can overlap; they are not a percentage, total, or final-readiness measure. Catalogue-ready means current metadata and source visibility for ordinary browsing, not that its previews are ready.`;
}
