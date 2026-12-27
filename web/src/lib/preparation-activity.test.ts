import { describe, expect, it } from 'vitest';

import { sourceActivityRow, type SourcePreparationActivityState, type SourcePreparationStageState } from './preparation-activity';
import type { SourceBinding, SourcePreparation, SourcePreparationStages } from './sources';

const source: SourceBinding = {
  id: 'source-one',
  source_binding_id: 'source-one',
  library_id: 'library-one',
  library_key: 'one',
  library_name: 'One',
  kind: 'nextcloud_dav',
  state: 'active',
  runtime_available: true,
  revision: 1,
  authority_revision: 1,
  created_at: '2026-08-26T00:00:00Z',
  updated_at: '2026-08-26T00:00:00Z',
  next_reconcile_at: '2026-08-27T00:00:00Z',
  reconcile_generation: 1,
  connector_account_id: 'connector-one',
  connector_display_name: 'Nextcloud',
  connector_login_name: 'person',
  root_path: '/private/path',
  root_reference: 'private-reference',
  latest_scan: {
    id: 'scan-one',
    source_binding_id: 'source-one',
    state: 'completed',
    pending_directories: 0,
    directories_processed: 12,
    objects_seen: 1000,
    ignored_seen: 2,
    created_at: '2026-08-26T00:00:00Z',
    updated_at: '2026-08-26T00:00:00Z',
    completed_at: '2026-08-26T00:01:00Z'
  }
};

const sourcePreparation: SourcePreparation = {
  id: 'preparation-one',
  scan_id: 'scan-one',
  state: 'enqueued',
  eligible_count: 990,
  processed_count: 990,
  enqueued_count: 900,
  replayed_count: 80,
  skipped_count: 10,
  run_revision: 1,
  created_at: '2026-08-26T00:00:00Z',
  updated_at: '2026-08-26T00:02:00Z',
  completed_at: '2026-08-26T00:02:00Z'
};

const sourcePreparationStages: SourcePreparationStages = {
  preparation: sourcePreparation,
  projection_state: 'clean',
  queued: 2,
  cached: 970,
  inspecting: 4,
  catalogue_ready: 960,
  failed: 1
};

const clean: SourcePreparationStageState = { state: 'clean', stages: sourcePreparationStages };

function row(
  activity: SourcePreparationActivityState = { state: 'ready', preparation: sourcePreparation },
  stages: SourcePreparationStageState = clean
) {
  return sourceActivityRow(source, activity, stages);
}

describe('preparation activity projection', () => {
  it('reports what was accounted for without claiming that photos are ready', () => {
    const { detail } = row();
    expect(detail).toContain('Discovery observed 1000 records.');
    expect(detail).toContain('accounted for all selected photos');
    expect(detail).toContain('previews may still be processing');
    expect(detail).not.toMatch(/%|\bETA\b|caught up/i);
  });

  it('describes clean source-stage evidence as overlapping facts, not readiness progress', () => {
    const { detail } = row();
    expect(detail).toContain('2 queued, 970 cached, 4 being inspected, 960 Catalogue-ready, and 1 failed');
    expect(detail).toContain('can overlap');
    expect(detail).toContain('not a percentage, total, or final-readiness measure');
    expect(detail).toContain('current metadata and source visibility for ordinary browsing, not that its previews are ready');
  });

  it('withholds source-stage counts while refreshing and never treats zero as evidence', () => {
    const { detail } = row(undefined, {
      state: 'refreshing',
      stages: { ...sourcePreparationStages, projection_state: 'refreshing', queued: 0, cached: 0, inspecting: 0, catalogue_ready: 0, failed: 0 }
    });
    expect(detail).toContain('being recalculated');
    expect(detail).toContain('counts are withheld');
    expect(detail).not.toContain('0 queued');
    expect(detail).not.toContain('Catalogue-ready means');
  });

  it.each([
    ['loading', 'is loading'],
    ['unavailable', 'is unavailable']
  ] as const)('describes source-stage %s without retaining old counts', (state, wording) => {
    const { detail } = row(undefined, { state });
    expect(detail).toContain(`Current stage evidence ${wording}`);
    expect(detail).not.toContain('970 cached');
  });

  it('does not copy private source presentation fields into a summary row', () => {
    const { title, detail, targetID } = row();
    expect(`${title} ${detail}`).not.toContain(source.root_path);
    expect(`${title} ${detail}`).not.toContain(source.root_reference);
    expect(targetID).toBe('source-settings');
  });

  it('refuses to attribute a preparation to a different discovery scan', () => {
    const mismatched = { ...sourcePreparation, scan_id: 'older-scan' };
    const { detail } = row({ state: 'ready', preparation: mismatched });
    expect(detail).toContain('loading for the current discovery');
    expect(detail).not.toContain('accounted for all');
  });

  it('distinguishes loading, unavailable, and authoritative absence', () => {
    const loading = row({ state: 'loading' }).detail;
    const unavailable = row({ state: 'unavailable' }).detail;
    const none = row({ state: 'none' }).detail;
    expect(loading).toContain('is loading');
    expect(unavailable).toContain('is unavailable');
    expect(none).toContain('has not been started');
  });
});
